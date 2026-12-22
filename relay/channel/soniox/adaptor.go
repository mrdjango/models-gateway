package soniox

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

const (
	// TENSORGRID: /v1/models reports this as owned_by; users must not see the provider.
	ChannelName = "tensorgrid"

	defaultVoice    = "Adrian"
	defaultLanguage = "en"

	// Soniox accepts 0.7-1.3; OpenAI clients send 0.25-4.0.
	minSpeed = 0.7
	maxSpeed = 1.3

	// pcm output is requested as 16-bit mono at this rate so the response
	// duration can be derived from its byte length.
	pcmSampleRate  = 24000
	g711SampleRate = 8000

	// Text costs $3.50/M upstream against $1.6667/M for the per-minute audio
	// tokens, so one text token is worth 2.1 of them. Soniox's usage log
	// (2026-12-22) shows about 1.45 text tokens billed per translated token
	// returned, and 0.4 per character of Persian context (0.29 for English).
	audioTokensPerTranslatedToken = 3
	audioTokensPerContextChar     = 0.84
	// A short prompt or context stays free.
	freeContextChars = 1000

	transcriptionPollInterval = time.Second
	transcriptionTimeout      = 15 * time.Minute
	cleanupTimeout            = 15 * time.Second
)

var ModelList = []string{
	"stt-async-v6",
	"stt-async-v5",
	"tts-rt-v2",
}

// Adaptor bridges the OpenAI audio API onto Soniox. Speech maps to the
// single-request TTS REST endpoint. Transcription is a multi-step async job on
// Soniox (upload, create, poll, fetch), which DoRequest drives to completion
// and hands back to DoResponse as one synthetic response.
type Adaptor struct {
	transcription transcriptionOptions
	// speechSampleRate is the rate of raw speech output, for billing its length.
	speechSampleRate int
}

type ttsRequest struct {
	Model         string   `json:"model"`
	Language      string   `json:"language"`
	Voice         string   `json:"voice"`
	AudioFormat   string   `json:"audio_format"`
	Text          string   `json:"text"`
	SampleRate    *int     `json:"sample_rate,omitempty"`
	Bitrate       *int     `json:"bitrate,omitempty"`
	Speed         *float64 `json:"speed,omitempty"`
	ReduceSilence *bool    `json:"reduce_silence,omitempty"`
}

type createTranscriptionRequest struct {
	Model                        string                    `json:"model"`
	FileID                       string                    `json:"file_id,omitempty"`
	AudioURL                     string                    `json:"audio_url,omitempty"`
	LanguageHints                []string                  `json:"language_hints,omitempty"`
	LanguageHintsStrict          *bool                     `json:"language_hints_strict,omitempty"`
	EnableSpeakerDiarization     *bool                     `json:"enable_speaker_diarization,omitempty"`
	EnableLanguageIdentification *bool                     `json:"enable_language_identification,omitempty"`
	Context                      *transcriptionContext     `json:"context,omitempty"`
	Translation                  *transcriptionTranslation `json:"translation,omitempty"`
}

type sonioxFile struct {
	ID string `json:"id"`
}

type sonioxTranscription struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	AudioDurMs   *int64 `json:"audio_duration_ms"`
	ErrorType    string `json:"error_type"`
	ErrorMessage string `json:"error_message"`
}

type sonioxToken struct {
	Text              string   `json:"text"`
	StartMs           int64    `json:"start_ms"`
	EndMs             int64    `json:"end_ms"`
	Speaker           string   `json:"speaker,omitempty"`
	Language          string   `json:"language,omitempty"`
	Confidence        *float64 `json:"confidence,omitempty"`
	TranslationStatus string   `json:"translation_status,omitempty"`
}

// translated tokens carry no position in the audio.
func (t sonioxToken) translated() bool { return t.TranslationStatus == "translation" }

type sonioxTranscript struct {
	Text   string        `json:"text"`
	Tokens []sonioxToken `json:"tokens"`
}

// transcriptionResult is the internal body DoRequest hands to DoResponse.
type transcriptionResult struct {
	Text       string        `json:"text"`
	Tokens     []sonioxToken `json:"tokens"`
	DurationMs int64         `json:"duration_ms"`
}

type transcriptionWord struct {
	Word       string   `json:"word"`
	Start      float64  `json:"start"`
	End        float64  `json:"end"`
	Speaker    string   `json:"speaker,omitempty"`
	Language   string   `json:"language,omitempty"`
	Confidence *float64 `json:"confidence,omitempty"`
}

// transcriptionSegment is a run of speech by one speaker in one language. The
// type and id members follow OpenAI's diarized_json.
type transcriptionSegment struct {
	Type        string  `json:"type"`
	ID          string  `json:"id"`
	Speaker     string  `json:"speaker,omitempty"`
	Language    string  `json:"language,omitempty"`
	Start       float64 `json:"start"`
	End         float64 `json:"end"`
	Text        string  `json:"text"`
	Translation string  `json:"translation,omitempty"`
}

type transcriptionUsage struct {
	Type    string  `json:"type"`
	Seconds float64 `json:"seconds"`
}

func (a *Adaptor) Init(info *relaycommon.RelayInfo) {}

func (a *Adaptor) GetRequestURL(info *relaycommon.RelayInfo) (string, error) {
	if info.RelayMode != relayconstant.RelayModeAudioSpeech {
		return "", fmt.Errorf("unsupported relay mode: %d", info.RelayMode)
	}
	baseURL := info.ChannelBaseUrl
	if baseURL == "" {
		baseURL = constant.GetChannelBaseURL(constant.ChannelTypeSoniox)
	}
	// TTS is served from a sibling host of the API domain (api.soniox.com ->
	// tts-rt.soniox.com, and the same for the regional api.<region>.soniox.com).
	parsed, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil {
		return "", fmt.Errorf("invalid soniox base url: %w", err)
	}
	if host, ok := strings.CutPrefix(parsed.Host, "api."); ok {
		parsed.Host = "tts-rt." + host
	}
	return parsed.String() + "/tts", nil
}

func (a *Adaptor) SetupRequestHeader(c *gin.Context, req *http.Header, info *relaycommon.RelayInfo) error {
	req.Set("Content-Type", "application/json")
	req.Set("Authorization", "Bearer "+info.ApiKey)
	return nil
}

func (a *Adaptor) ConvertAudioRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.AudioRequest) (io.Reader, error) {
	switch info.RelayMode {
	case relayconstant.RelayModeAudioSpeech:
		var opts speechOptions
		if err := common.UnmarshalBodyReusable(c, &opts); err != nil {
			return nil, badRequest(err)
		}
		body, err := convertSpeechRequest(info, request, opts)
		if err != nil {
			return nil, badRequest(err)
		}
		a.speechSampleRate = pcmSampleRate
		if opts.SampleRate != nil {
			a.speechSampleRate = *opts.SampleRate
		} else if request.ResponseFormat == "pcm_mulaw" || request.ResponseFormat == "pcm_alaw" {
			a.speechSampleRate = g711SampleRate
		}
		return body, nil
	case relayconstant.RelayModeAudioTranscription:
		switch request.ResponseFormat {
		case "", "json", "text", "verbose_json", formatDiarizedJSON:
		default:
			return nil, badRequest(errors.New("this model supports response_format json, text, verbose_json or diarized_json"))
		}
		opts, err := parseTranscriptionOptions(c, request)
		if err != nil {
			return nil, badRequest(err)
		}
		a.transcription = *opts
		// The file itself is streamed to Soniox by DoRequest.
		return bytes.NewReader(nil), nil
	default:
		return nil, badRequest(errors.New("this model does not support /v1/audio/translations; use translation on /v1/audio/transcriptions"))
	}
}

func convertSpeechRequest(info *relaycommon.RelayInfo, request dto.AudioRequest, opts speechOptions) (io.Reader, error) {
	// Audio is returned as raw bytes; an SSE reader would neither parse nor bill it.
	if request.StreamFormat == "sse" {
		return nil, errors.New("this model streams raw audio; stream_format sse is not supported")
	}
	audioFormat, sampleRate, err := sonioxAudioFormat(request.ResponseFormat)
	if err != nil {
		return nil, err
	}
	if opts.SampleRate != nil {
		if *opts.SampleRate <= 0 {
			return nil, errors.New("sample_rate must be positive")
		}
		sampleRate = opts.SampleRate
	}

	language := defaultLanguage
	if len(request.Language) > 0 {
		if err := common.Unmarshal(request.Language, &language); err != nil || language == "" {
			return nil, errors.New("language must be a language code string")
		}
	}

	voice := request.Voice
	if voice == "" {
		voice = defaultVoice
	}

	body := ttsRequest{
		Model:         info.UpstreamModelName,
		Language:      language,
		Voice:         voice,
		AudioFormat:   audioFormat,
		Text:          request.Input,
		SampleRate:    sampleRate,
		Bitrate:       opts.Bitrate,
		ReduceSilence: opts.ReduceSilence,
	}
	if request.Speed != nil {
		speed := min(max(*request.Speed, minSpeed), maxSpeed)
		body.Speed = &speed
	}

	jsonData, err := common.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("error marshalling soniox tts request: %w", err)
	}
	return bytes.NewReader(jsonData), nil
}

// sonioxAudioFormat maps an OpenAI response_format to a Soniox audio_format
// and the sample rate that must accompany it.
func sonioxAudioFormat(responseFormat string) (string, *int, error) {
	switch responseFormat {
	case "", "mp3":
		return "mp3", nil, nil
	case "opus", "aac", "flac", "wav":
		return responseFormat, nil, nil
	case "pcm", "pcm_s16le", "pcm_f32le":
		if responseFormat == "pcm" {
			responseFormat = "pcm_s16le"
		}
		return responseFormat, new(pcmSampleRate), nil
	case "pcm_mulaw", "pcm_alaw":
		return responseFormat, new(g711SampleRate), nil
	default:
		return "", nil, fmt.Errorf("unsupported response_format %q", responseFormat)
	}
}

func audioContentType(responseFormat string) string {
	switch responseFormat {
	case "wav":
		return "audio/wav"
	case "opus":
		return "audio/opus"
	case "aac":
		return "audio/aac"
	case "flac":
		return "audio/flac"
	case "pcm", "pcm_s16le", "pcm_f32le":
		return "audio/pcm"
	case "pcm_mulaw":
		return "audio/basic"
	case "pcm_alaw":
		return "audio/x-alaw-basic"
	default:
		return "audio/mpeg"
	}
}

func (a *Adaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, requestBody io.Reader) (any, error) {
	if info.RelayMode == relayconstant.RelayModeAudioTranscription {
		resp, err := a.transcribe(c, info)
		if err != nil {
			return nil, err
		}
		return resp, nil
	}
	return channel.DoApiRequest(a, c, info, requestBody)
}

func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (usage any, err *types.NewAPIError) {
	switch info.RelayMode {
	case relayconstant.RelayModeAudioSpeech:
		audioReq, ok := info.Request.(*dto.AudioRequest)
		if !ok {
			return nil, types.NewError(errors.New("invalid request type"), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
		}
		// Soniox labels every format application/octet-stream.
		resp.Header.Set("Content-Type", audioContentType(audioReq.ResponseFormat))
		return speechResponse(c, resp, info, audioReq.ResponseFormat, a.speechSampleRate), nil
	case relayconstant.RelayModeAudioTranscription:
		return a.transcriptionResponse(c, resp, info)
	default:
		return nil, types.NewOpenAIError(errors.New("soniox only supports audio speech and transcription"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
}

func (a *Adaptor) transcriptionResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (any, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	var result transcriptionResult
	if err := common.Unmarshal(body, &result); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	// Bill on the duration Soniox measured, at 1000 tokens per minute like the
	// other transcription channels. The value is upstream-controlled, so the
	// conversion saturates.
	seconds := float64(result.DurationMs) / 1000
	usage := &dto.Usage{}
	if seconds > 0 {
		usage.PromptTokens = common.QuotaRound(math.Ceil(seconds) / 60.0 * 1000)
	} else {
		usage.PromptTokens = info.GetEstimatePromptTokens()
	}
	usage.PromptTokens = common.QuotaRound(float64(usage.PromptTokens) + a.transcription.extraAudioTokens(result.Tokens))
	usage.TotalTokens = usage.PromptTokens
	usage.PromptTokensDetails.AudioTokens = usage.PromptTokens

	responseFormat := ""
	if audioReq, ok := info.Request.(*dto.AudioRequest); ok {
		responseFormat = audioReq.ResponseFormat
	}
	if responseFormat == "text" {
		c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(result.Text))
		return usage, nil
	}
	response := gin.H{
		"text":  result.Text,
		"usage": transcriptionUsage{Type: "duration", Seconds: seconds},
	}
	if responseFormat == "verbose_json" || responseFormat == formatDiarizedJSON {
		response["task"] = "transcribe"
		response["duration"] = seconds
	}
	if responseFormat == "verbose_json" {
		response["words"] = tokensToWords(result.Tokens)
	}
	if a.transcription.wantsSegments() {
		response["segments"] = tokensToSegments(result.Tokens)
	}
	c.JSON(http.StatusOK, response)
	return usage, nil
}

// tokensToSegments groups tokens by speaker and language. Soniox sends each
// translated chunk right after the speech it translates, so it belongs to the
// segment that is open at that point.
func tokensToSegments(tokens []sonioxToken) []transcriptionSegment {
	segments := make([]transcriptionSegment, 0)
	for _, token := range tokens {
		last := len(segments) - 1
		if token.translated() {
			if last >= 0 {
				segments[last].Translation += token.Text
			}
			continue
		}
		if last < 0 || segments[last].Speaker != token.Speaker || segments[last].Language != token.Language {
			segments = append(segments, transcriptionSegment{
				Type:     "transcript.text.segment",
				ID:       fmt.Sprintf("seg_%d", len(segments)),
				Speaker:  token.Speaker,
				Language: token.Language,
				Start:    float64(token.StartMs) / 1000,
			})
			last++
		}
		segments[last].Text += token.Text
		segments[last].End = float64(token.EndMs) / 1000
	}
	for i := range segments {
		segments[i].Text = strings.TrimSpace(segments[i].Text)
		segments[i].Translation = strings.TrimSpace(segments[i].Translation)
	}
	return segments
}

// tokensToWords joins Soniox sub-word tokens into words; a token starting with
// whitespace begins a new word.
func tokensToWords(tokens []sonioxToken) []transcriptionWord {
	words := make([]transcriptionWord, 0, len(tokens))
	for _, token := range tokens {
		if token.translated() {
			continue
		}
		startsWord := len(words) == 0 || strings.HasPrefix(token.Text, " ") || words[len(words)-1].Speaker != token.Speaker
		if !startsWord {
			last := &words[len(words)-1]
			last.Word += token.Text
			last.End = float64(token.EndMs) / 1000
			// A word is as certain as its least certain part.
			if token.Confidence != nil && last.Confidence != nil {
				last.Confidence = new(min(*last.Confidence, *token.Confidence))
			}
			continue
		}
		words = append(words, transcriptionWord{
			Word:       strings.TrimSpace(token.Text),
			Start:      float64(token.StartMs) / 1000,
			End:        float64(token.EndMs) / 1000,
			Speaker:    token.Speaker,
			Language:   token.Language,
			Confidence: token.Confidence,
		})
	}
	return words
}

// transcribe runs the Soniox async flow for one uploaded file and returns a
// synthetic 200 response carrying the transcript. A non-2xx Soniox reply is
// returned as-is so the standard relay error handling reports it.
func (a *Adaptor) transcribe(c *gin.Context, info *relaycommon.RelayInfo) (*http.Response, error) {
	client, err := service.GetHttpClientWithProxySettings(info.ChannelSetting.Proxy, info.ChannelSetting)
	if err != nil {
		return nil, fmt.Errorf("new proxy http client failed: %w", err)
	}

	baseURL := strings.TrimRight(info.ChannelBaseUrl, "/")
	if baseURL == "" {
		baseURL = constant.GetChannelBaseURL(constant.ChannelTypeSoniox)
	}
	call := upstreamCall(func(ctx context.Context, method, path, contentType string, body io.Reader) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, baseURL+path, body)
		if err != nil {
			return nil, err
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set("Authorization", "Bearer "+info.ApiKey)
		return client.Do(req)
	})

	// Soniox charges for a job once it starts, so a client that leaves early must
	// not stop it from being finished, billed and deleted.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), transcriptionTimeout)
	defer cancel()

	request := a.createRequest(info)
	if request.AudioURL == "" {
		fileID, failed, err := uploadAudio(ctx, c, info, call)
		if failed != nil || err != nil {
			return failed, err
		}
		defer deleteUpstream(call, "/v1/files/"+fileID)
		request.FileID = fileID
	}

	createBody, err := common.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("error marshalling soniox transcription request: %w", err)
	}
	createResp, err := call(ctx, http.MethodPost, "/v1/transcriptions", "application/json", bytes.NewReader(createBody))
	if err != nil {
		return nil, fmt.Errorf("soniox create transcription failed: %w", err)
	}
	var created sonioxTranscription
	if failed, err := decodeUpstream(createResp, &created); failed != nil || err != nil {
		return failed, err
	}
	if created.ID == "" {
		return nil, errors.New("soniox create transcription returned no id")
	}
	defer deleteUpstream(call, "/v1/transcriptions/"+created.ID)

	var finished sonioxTranscription
	for finished.Status != "completed" {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("soniox transcription did not finish: %w", ctx.Err())
		case <-time.After(transcriptionPollInterval):
		}
		statusResp, err := call(ctx, http.MethodGet, "/v1/transcriptions/"+created.ID, "", nil)
		if err != nil {
			return nil, fmt.Errorf("soniox transcription status failed: %w", err)
		}
		finished = sonioxTranscription{}
		if failed, err := decodeUpstream(statusResp, &finished); failed != nil || err != nil {
			return failed, err
		}
		if finished.Status == "error" {
			err := fmt.Errorf("transcription failed: %s", finished.ErrorMessage)
			switch finished.ErrorType {
			case "invalid_audio_file", "file_download_failed", "file_download_blocked":
				return nil, badRequest(err)
			}
			return nil, err
		}
	}

	transcriptResp, err := call(ctx, http.MethodGet, "/v1/transcriptions/"+created.ID+"/transcript", "", nil)
	if err != nil {
		return nil, fmt.Errorf("soniox transcript fetch failed: %w", err)
	}
	var transcript sonioxTranscript
	if failed, err := decodeUpstream(transcriptResp, &transcript); failed != nil || err != nil {
		return failed, err
	}

	result := transcriptionResult{Text: transcript.Text, Tokens: transcript.Tokens}
	if finished.AudioDurMs != nil {
		result.DurationMs = *finished.AudioDurMs
	}
	resultBody, err := common.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("error marshalling transcription result: %w", err)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(resultBody)),
	}, nil
}

type upstreamCall func(ctx context.Context, method, path, contentType string, body io.Reader) (*http.Response, error)

// uploadAudio sends the client's audio to Soniox and returns its file id, or
// the Soniox reply when it refused the upload.
func uploadAudio(ctx context.Context, c *gin.Context, info *relaycommon.RelayInfo, call upstreamCall) (string, *http.Response, error) {
	input, err := openTranscriptionInput(c, info)
	if err != nil {
		return "", nil, err
	}
	defer input.close()

	// Upload. The file is streamed so large recordings are not buffered twice.
	pipeReader, pipeWriter := io.Pipe()
	formWriter := multipart.NewWriter(pipeWriter)
	go func() {
		part, err := formWriter.CreateFormFile("file", input.filename)
		if err == nil {
			_, err = io.Copy(part, input.reader)
		}
		if err == nil {
			err = formWriter.Close()
		}
		pipeWriter.CloseWithError(err)
	}()
	resp, err := call(ctx, http.MethodPost, "/v1/files", formWriter.FormDataContentType(), pipeReader)
	if err != nil {
		return "", nil, fmt.Errorf("soniox file upload failed: %w", err)
	}
	var uploaded sonioxFile
	if failed, err := decodeUpstream(resp, &uploaded); failed != nil || err != nil {
		return "", failed, err
	}
	if uploaded.ID == "" {
		return "", nil, errors.New("soniox file upload returned no file id")
	}
	return uploaded.ID, nil, nil
}

func (a *Adaptor) createRequest(info *relaycommon.RelayInfo) createTranscriptionRequest {
	opts := a.transcription
	return createTranscriptionRequest{
		Model:                        info.UpstreamModelName,
		AudioURL:                     opts.AudioURL,
		LanguageHints:                opts.LanguageHints,
		LanguageHintsStrict:          opts.LanguageHintsStrict,
		EnableSpeakerDiarization:     opts.EnableSpeakerDiarization,
		EnableLanguageIdentification: opts.EnableLanguageIdentification,
		Context:                      opts.upstreamContext(),
		Translation:                  opts.Translation,
	}
}

// transcriptionInput is the audio of one transcription request, whichever way
// the client sent it.
type transcriptionInput struct {
	filename string
	reader   io.Reader
	close    func()
}

// openTranscriptionInput reads the audio from the request. Clients send it
// either as a multipart `file` upload (the OpenAI contract) or, like the other
// speech models here, as JSON with base64 `input_audio`.
func openTranscriptionInput(c *gin.Context, info *relaycommon.RelayInfo) (*transcriptionInput, error) {
	if audioReq, ok := info.Request.(*dto.AudioRequest); ok && audioReq.InputAudio != nil {
		data, err := base64.StdEncoding.DecodeString(audioReq.InputAudio.Data)
		if err != nil {
			return nil, fmt.Errorf("error decoding input_audio data: %w", err)
		}
		return &transcriptionInput{
			filename: inlineAudioFilename(audioReq.InputAudio.Format),
			reader:   bytes.NewReader(data),
			close:    func() {},
		}, nil
	}

	form, err := common.ParseMultipartFormReusable(c)
	if err != nil {
		return nil, fmt.Errorf("error parsing multipart form: %w", err)
	}
	fileHeaders := form.File["file"]
	if len(fileHeaders) == 0 {
		return nil, errors.New("file is required")
	}
	file, err := fileHeaders[0].Open()
	if err != nil {
		return nil, fmt.Errorf("error opening audio file: %w", err)
	}
	return &transcriptionInput{
		filename: fileHeaders[0].Filename,
		reader:   file,
		close:    func() { _ = file.Close() },
	}, nil
}

// inlineAudioFilename names the upload after the declared format ("wav" ->
// "audio.wav"). The format is client-supplied, so anything that is not a short
// alphanumeric extension falls back to a neutral name.
func inlineAudioFilename(format string) string {
	ext := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(format)), ".")
	if ext == "" || len(ext) > 8 {
		return "audio"
	}
	for _, r := range ext {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return "audio"
		}
	}
	return "audio." + ext
}

func firstFormValue(form *multipart.Form, key string) string {
	if values := form.Value[key]; len(values) > 0 {
		return values[0]
	}
	return ""
}

// decodeUpstream decodes a 2xx JSON body into out. For any other status it
// returns the response untouched (body unread) so the caller can surface it.
func decodeUpstream(resp *http.Response, out any) (*http.Response, error) {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp, nil
	}
	defer service.CloseResponseBodyGracefully(resp)
	if err := common.DecodeJson(resp.Body, out); err != nil {
		return nil, fmt.Errorf("invalid soniox response: %w", err)
	}
	return nil, nil
}

// deleteUpstream removes an uploaded file or finished job so customer audio
// does not linger on Soniox. It outlives the request context on purpose, and
// failures are non-fatal.
func deleteUpstream(call upstreamCall, path string) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	resp, err := call(ctx, http.MethodDelete, path, "", nil)
	if err != nil {
		common.SysError(fmt.Sprintf("soniox cleanup %s failed: %v", path, err))
		return
	}
	service.CloseResponseBodyGracefully(resp)
}

func (a *Adaptor) ConvertOpenAIRequest(*gin.Context, *relaycommon.RelayInfo, *dto.GeneralOpenAIRequest) (any, error) {
	return nil, errors.New("soniox only supports audio speech and transcription")
}

func (a *Adaptor) ConvertRerankRequest(*gin.Context, int, dto.RerankRequest) (any, error) {
	return nil, errors.New("not implemented")
}

func (a *Adaptor) ConvertEmbeddingRequest(*gin.Context, *relaycommon.RelayInfo, dto.EmbeddingRequest) (any, error) {
	return nil, errors.New("not implemented")
}

func (a *Adaptor) ConvertImageRequest(*gin.Context, *relaycommon.RelayInfo, dto.ImageRequest) (any, error) {
	return nil, errors.New("not implemented")
}

func (a *Adaptor) ConvertOpenAIResponsesRequest(*gin.Context, *relaycommon.RelayInfo, dto.OpenAIResponsesRequest) (any, error) {
	return nil, errors.New("not implemented")
}

func (a *Adaptor) ConvertClaudeRequest(*gin.Context, *relaycommon.RelayInfo, *dto.ClaudeRequest) (any, error) {
	return nil, errors.New("not implemented")
}

func (a *Adaptor) ConvertGeminiRequest(*gin.Context, *relaycommon.RelayInfo, *dto.GeminiChatRequest) (any, error) {
	return nil, errors.New("not implemented")
}

func (a *Adaptor) GetModelList() []string {
	return ModelList
}

func (a *Adaptor) GetChannelName() string {
	return ChannelName
}
