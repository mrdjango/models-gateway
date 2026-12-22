package soniox

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConvertSpeechRequest(t *testing.T) {
	speed := 4.0
	info := &relaycommon.RelayInfo{
		RelayMode:   relayconstant.RelayModeAudioSpeech,
		ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "tts-rt-v2"},
	}

	tests := []struct {
		name    string
		request dto.AudioRequest
		opts    speechOptions
		want    string
		wantErr bool
	}{
		{
			name:    "defaults",
			request: dto.AudioRequest{Input: "hi"},
			want:    `{"model":"tts-rt-v2","language":"en","voice":"Adrian","audio_format":"mp3","text":"hi"}`,
		},
		{
			name: "pcm pins the sample rate and speed is clamped",
			request: dto.AudioRequest{
				Input: "hi", Voice: "Daniel", ResponseFormat: "pcm", Speed: &speed,
				Language: []byte(`"fa"`),
			},
			want: `{"model":"tts-rt-v2","language":"fa","voice":"Daniel","audio_format":"pcm_s16le","text":"hi","sample_rate":24000,"speed":1.3}`,
		},
		{
			name:    "audio options are passed on",
			request: dto.AudioRequest{Input: "hi", ResponseFormat: "opus"},
			opts:    speechOptions{SampleRate: new(48000), Bitrate: new(96000), ReduceSilence: new(false)},
			want:    `{"model":"tts-rt-v2","language":"en","voice":"Adrian","audio_format":"opus","text":"hi","sample_rate":48000,"bitrate":96000,"reduce_silence":false}`,
		},
		{
			name:    "telephony formats run at 8 kHz",
			request: dto.AudioRequest{Input: "hi", ResponseFormat: "pcm_mulaw"},
			want:    `{"model":"tts-rt-v2","language":"en","voice":"Adrian","audio_format":"pcm_mulaw","text":"hi","sample_rate":8000}`,
		},
		{
			name:    "a sample rate that cannot be billed is rejected",
			request: dto.AudioRequest{Input: "hi", ResponseFormat: "pcm"},
			opts:    speechOptions{SampleRate: new(0)},
			wantErr: true,
		},
		{
			name:    "SSE is rejected because it would go unbilled",
			request: dto.AudioRequest{Input: "hi", StreamFormat: "sse"},
			wantErr: true,
		},
		{
			name:    "unknown format is rejected",
			request: dto.AudioRequest{Input: "hi", ResponseFormat: "ogg"},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := convertSpeechRequest(info, tt.request, tt.opts)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			got, err := io.ReadAll(body)
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(got))
		})
	}
}

func TestGetRequestURLUsesTTSHost(t *testing.T) {
	tests := []struct{ base, want string }{
		{"", "https://tts-rt.soniox.com/tts"},
		{"https://api.soniox.com/", "https://tts-rt.soniox.com/tts"},
		{"https://api.eu.soniox.com", "https://tts-rt.eu.soniox.com/tts"},
		{"https://proxy.example.com", "https://proxy.example.com/tts"},
	}
	for _, tt := range tests {
		info := &relaycommon.RelayInfo{
			RelayMode:   relayconstant.RelayModeAudioSpeech,
			ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: tt.base},
		}
		got, err := (&Adaptor{}).GetRequestURL(info)
		require.NoError(t, err)
		assert.Equal(t, tt.want, got, tt.base)
	}
}

func TestTokensToWords(t *testing.T) {
	words := tokensToWords([]sonioxToken{
		{Text: "H", StartMs: 210, EndMs: 270},
		{Text: "ello", StartMs: 390, EndMs: 450},
		{Text: " world", StartMs: 510, EndMs: 900},
		{Text: ".", StartMs: 900, EndMs: 930},
	})
	assert.Equal(t, []transcriptionWord{
		{Word: "Hello", Start: 0.21, End: 0.45},
		{Word: "world.", Start: 0.51, End: 0.93},
	}, words)
}

// fakeSoniox serves the async STT flow and records what it saw.
type fakeSoniox struct {
	mu      sync.Mutex
	polls   int
	calls   []string
	auth    string
	fileBuf []byte
	// transcript overrides the default transcript body.
	transcript string
	create     createTranscriptionRequest
}

func (f *fakeSoniox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	f.auth = r.Header.Get("Authorization")
	switch r.Method + " " + r.URL.Path {
	case "POST /v1/files":
		file, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.fileBuf, _ = io.ReadAll(file)
		_, _ = w.Write([]byte(`{"id":"file-1"}`))
	case "POST /v1/transcriptions":
		_ = common.DecodeJson(r.Body, &f.create)
		_, _ = w.Write([]byte(`{"id":"tr-1","status":"queued"}`))
	case "GET /v1/transcriptions/tr-1":
		f.polls++
		if f.polls < 2 {
			_, _ = w.Write([]byte(`{"id":"tr-1","status":"processing"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"tr-1","status":"completed","audio_duration_ms":61000}`))
	case "GET /v1/transcriptions/tr-1/transcript":
		if f.transcript != "" {
			_, _ = w.Write([]byte(f.transcript))
			return
		}
		_, _ = w.Write([]byte(`{"id":"tr-1","text":"Hello world","tokens":[{"text":"Hello","start_ms":0,"end_ms":400},{"text":" world","start_ms":500,"end_ms":900}]}`))
	case "DELETE /v1/transcriptions/tr-1", "DELETE /v1/files/file-1":
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func newTranscriptionContext(t *testing.T, fields map[string]string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "call.wav")
	require.NoError(t, err)
	_, err = part.Write([]byte("RIFFdata"))
	require.NoError(t, err)
	for k, v := range fields {
		require.NoError(t, form.WriteField(k, v))
	}
	require.NoError(t, form.Close())

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &body)
	c.Request.Header.Set("Content-Type", form.FormDataContentType())
	return c, recorder
}

func TestTranscribeRunsAsyncFlowAndBillsMeasuredDuration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &fakeSoniox{}
	server := httptest.NewServer(upstream)
	defer server.Close()

	c, recorder := newTranscriptionContext(t, map[string]string{"language": "en", "prompt": "Acme Corp", "response_format": "verbose_json"})
	audioReq := &dto.AudioRequest{Model: "stt-async-v6", ResponseFormat: "verbose_json"}
	info := &relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeAudioTranscription,
		Request:   audioReq,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelBaseUrl:    server.URL,
			ApiKey:            "test-key",
			UpstreamModelName: "stt-async-v6",
		},
	}

	adaptor := &Adaptor{}
	_, err := adaptor.ConvertAudioRequest(c, info, *audioReq)
	require.NoError(t, err)
	respAny, err := adaptor.DoRequest(c, info, nil)
	require.NoError(t, err)
	usage, apiErr := adaptor.DoResponse(c, respAny.(*http.Response), info)
	require.Nil(t, apiErr)

	assert.Equal(t, "Bearer test-key", upstream.auth)
	assert.Equal(t, []byte("RIFFdata"), upstream.fileBuf)
	assert.Equal(t, "stt-async-v6", upstream.create.Model)
	assert.Equal(t, "file-1", upstream.create.FileID)
	assert.Equal(t, []string{"en"}, upstream.create.LanguageHints)
	require.NotNil(t, upstream.create.Context)
	assert.Equal(t, "Acme Corp", upstream.create.Context.Text)
	// Uploaded audio and the finished job are both removed from Soniox.
	assert.Contains(t, upstream.calls, "DELETE /v1/files/file-1")
	assert.Contains(t, upstream.calls, "DELETE /v1/transcriptions/tr-1")

	assert.JSONEq(t,
		`{"task":"transcribe","duration":61,"text":"Hello world","words":[{"word":"Hello","start":0,"end":0.4},{"word":"world","start":0.5,"end":0.9}],"usage":{"type":"duration","seconds":61}}`,
		recorder.Body.String())

	// 61s -> 61/60 minutes at 1000 tokens per minute (1016.67 rounds to 1017), all audio.
	billed, ok := usage.(*dto.Usage)
	require.True(t, ok)
	assert.Equal(t, 1017, billed.PromptTokens)
	assert.Equal(t, 1017, billed.PromptTokensDetails.AudioTokens)
}

func TestTranscribeSurfacesUpstreamErrorResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error_type":"unauthenticated","error_message":"bad key"}`))
	}))
	defer server.Close()

	c, _ := newTranscriptionContext(t, nil)
	info := &relaycommon.RelayInfo{
		RelayMode:   relayconstant.RelayModeAudioTranscription,
		ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: server.URL, ApiKey: "bad"},
	}
	respAny, err := (&Adaptor{}).DoRequest(c, info, nil)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, respAny.(*http.Response).StatusCode)
}

func TestConvertAudioRequestRejectsUnsupportedModes(t *testing.T) {
	info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeAudioTranscription}
	_, err := (&Adaptor{}).ConvertAudioRequest(nil, info, dto.AudioRequest{ResponseFormat: "srt"})
	require.Error(t, err)
	info.RelayMode = relayconstant.RelayModeAudioTranslation
	_, err = (&Adaptor{}).ConvertAudioRequest(nil, info, dto.AudioRequest{})
	require.Error(t, err)
}

func TestTranscribeAcceptsInlineBase64Audio(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &fakeSoniox{}
	server := httptest.NewServer(upstream)
	defer server.Close()

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions",
		bytes.NewReader([]byte(`{"language":"fa","prompt":"Acme Corp"}`)))
	c.Request.Header.Set("Content-Type", "application/json")

	audioReq := &dto.AudioRequest{
		Model:          "stt-async-v6",
		ResponseFormat: "json",
		Language:       []byte(`"fa"`),
		InputAudio:     &dto.AudioInput{Data: base64.StdEncoding.EncodeToString([]byte("RIFFdata")), Format: ".WAV"},
	}
	info := &relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeAudioTranscription,
		Request:   audioReq,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelBaseUrl:    server.URL,
			ApiKey:            "test-key",
			UpstreamModelName: "stt-async-v6",
		},
	}

	adaptor := &Adaptor{}
	_, err := adaptor.ConvertAudioRequest(c, info, *audioReq)
	require.NoError(t, err)
	respAny, err := adaptor.DoRequest(c, info, nil)
	require.NoError(t, err)
	_, apiErr := adaptor.DoResponse(c, respAny.(*http.Response), info)
	require.Nil(t, apiErr)

	assert.Equal(t, []byte("RIFFdata"), upstream.fileBuf)
	assert.Equal(t, []string{"fa"}, upstream.create.LanguageHints)
	require.NotNil(t, upstream.create.Context)
	assert.Equal(t, "Acme Corp", upstream.create.Context.Text)
	assert.JSONEq(t, `{"text":"Hello world","usage":{"type":"duration","seconds":61}}`, recorder.Body.String())
}

func TestTranscribeRejectsUndecodableInlineAudio(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", bytes.NewReader(nil))
	info := &relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeAudioTranscription,
		Request: &dto.AudioRequest{
			Model:      "stt-async-v6",
			InputAudio: &dto.AudioInput{Data: "not-base64!!!", Format: "wav"},
		},
		ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: "http://127.0.0.1:1", ApiKey: "k"},
	}
	_, err := (&Adaptor{}).DoRequest(c, info, nil)
	require.ErrorContains(t, err, "error decoding input_audio data")
}

func TestInlineAudioFilename(t *testing.T) {
	for format, want := range map[string]string{
		"wav":           "audio.wav",
		".MP3":          "audio.mp3",
		" m4a ":         "audio.m4a",
		"":              "audio",
		"wav\"; x=y":    "audio",
		"../../etc":     "audio",
		"waytoolongfmt": "audio",
	} {
		assert.Equal(t, want, inlineAudioFilename(format), "format %q", format)
	}
}

// twoSpeakers is the shape Soniox returns: translated tokens follow the speech
// they translate and carry no position.
const twoSpeakers = `{"id":"tr-1","text":"سلام، خوبی؟ Yes.","tokens":[
	{"text":"سلام،","start_ms":200,"end_ms":700,"confidence":0.9,"speaker":"1","language":"fa","translation_status":"original"},
	{"text":"Hello,","start_ms":0,"end_ms":0,"confidence":0.6,"speaker":"1","language":"en","translation_status":"translation"},
	{"text":" خو","start_ms":900,"end_ms":1000,"confidence":0.9,"speaker":"1","language":"fa","translation_status":"original"},
	{"text":"بی؟","start_ms":1000,"end_ms":1300,"confidence":0.8,"speaker":"1","language":"fa","translation_status":"original"},
	{"text":" are you well?","start_ms":0,"end_ms":0,"confidence":0.9,"speaker":"1","language":"en","translation_status":"translation"},
	{"text":" Yes.","start_ms":2000,"end_ms":2400,"confidence":1,"speaker":"2","language":"en","translation_status":"none"}]}`

func runTranscription(t *testing.T, upstream *fakeSoniox, c *gin.Context, format string) *dto.Usage {
	t.Helper()
	server := httptest.NewServer(upstream)
	defer server.Close()
	audioReq := &dto.AudioRequest{Model: "stt-async-v6", ResponseFormat: format}
	info := &relaycommon.RelayInfo{
		RelayMode:   relayconstant.RelayModeAudioTranscription,
		Request:     audioReq,
		ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: server.URL, ApiKey: "k", UpstreamModelName: "stt-async-v6"},
	}
	adaptor := &Adaptor{}
	_, err := adaptor.ConvertAudioRequest(c, info, *audioReq)
	require.NoError(t, err)
	resp, err := adaptor.DoRequest(c, info, nil)
	require.NoError(t, err)
	usage, apiErr := adaptor.DoResponse(c, resp.(*http.Response), info)
	require.Nil(t, apiErr)
	return usage.(*dto.Usage)
}

func TestTranscribeSpeakersAndTranslation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	segments := `[{"type":"transcript.text.segment","id":"seg_0","speaker":"1","language":"fa","start":0.2,"end":1.3,"text":"سلام، خوبی؟","translation":"Hello, are you well?"},
		{"type":"transcript.text.segment","id":"seg_1","speaker":"2","language":"en","start":2,"end":2.4,"text":"Yes."}]`
	fields := map[string]string{
		"language":                       "fa",
		"language_hints":                 `["fa","en"]`,
		"enable_language_identification": "true",
		"translation":                    `{"type":"one_way","target_language":"en"}`,
		"context":                        `{"terms":["TensorGrid"]}`,
	}

	upstream := &fakeSoniox{transcript: twoSpeakers}
	c, recorder := newTranscriptionContext(t, fields)
	usage := runTranscription(t, upstream, c, "diarized_json")
	assert.JSONEq(t, `{"task":"transcribe","duration":61,"text":"سلام، خوبی؟ Yes.","segments":`+segments+`,"usage":{"type":"duration","seconds":61}}`, recorder.Body.String())
	assert.Equal(t, []string{"fa", "en"}, upstream.create.LanguageHints)
	assert.Equal(t, new(true), upstream.create.EnableSpeakerDiarization, "diarized_json turns speakers on")
	assert.Equal(t, new(true), upstream.create.EnableLanguageIdentification)
	assert.Equal(t, &transcriptionTranslation{Type: "one_way", TargetLanguage: "en"}, upstream.create.Translation)
	assert.Equal(t, []string{"TensorGrid"}, upstream.create.Context.Terms)
	// 1017 for the audio, plus 2 translated tokens at 3.
	assert.Equal(t, 1023, usage.PromptTokens)
	assert.Equal(t, 1023, usage.PromptTokensDetails.AudioTokens)

	c, recorder = newTranscriptionContext(t, map[string]string{"enable_speaker_diarization": "true", "context": "dental clinic"})
	upstream = &fakeSoniox{transcript: twoSpeakers}
	runTranscription(t, upstream, c, "verbose_json")
	assert.Equal(t, "dental clinic", upstream.create.Context.Text, "plain text works in a form")
	var verbose struct {
		Words []transcriptionWord `json:"words"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &verbose))
	assert.Equal(t, []transcriptionWord{
		{Word: "سلام،", Start: 0.2, End: 0.7, Speaker: "1", Language: "fa", Confidence: new(0.9)},
		{Word: "خوبی؟", Start: 0.9, End: 1.3, Speaker: "1", Language: "fa", Confidence: new(0.8)},
		{Word: "Yes.", Start: 2, End: 2.4, Speaker: "2", Language: "en", Confidence: new(1.0)},
	}, verbose.Words, "translated tokens are not words of the recording")
}

func TestPromptAndContextShareOneFreeAllowance(t *testing.T) {
	long := strings.Repeat("آ", 1100)
	assert.Zero(t, (&transcriptionOptions{Prompt: long[:2000]}).extraAudioTokens(nil))
	// 100 characters over the allowance, whichever field they came in.
	assert.InDelta(t, 84, (&transcriptionOptions{Prompt: long}).extraAudioTokens(nil), 0.001)
	assert.InDelta(t, 84, (&transcriptionOptions{Context: &transcriptionContext{Text: long}}).extraAudioTokens(nil), 0.001)
}

// Soniox charges for a started job, so it is finished and billed regardless.
func TestTranscribeFinishesWhenTheClientLeaves(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := newTranscriptionContext(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.Request = c.Request.WithContext(ctx)
	upstream := &fakeSoniox{}
	assert.Equal(t, 1017, runTranscription(t, upstream, c, "json").PromptTokens)
	assert.Contains(t, upstream.calls, "DELETE /v1/transcriptions/tr-1")
}

func TestTranscribeFromURLUploadsNothing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions",
		bytes.NewReader([]byte(`{"audio_url":"https://example.com/a.mp3","context":"clinic","language_hints_strict":false}`)))
	c.Request.Header.Set("Content-Type", "application/json")
	upstream := &fakeSoniox{}
	runTranscription(t, upstream, c, "json")
	assert.Equal(t, "https://example.com/a.mp3", upstream.create.AudioURL)
	assert.Empty(t, upstream.create.FileID)
	assert.Equal(t, "clinic", upstream.create.Context.Text)
	assert.Equal(t, new(false), upstream.create.LanguageHintsStrict)
	assert.NotContains(t, upstream.calls, "POST /v1/files")
	assert.JSONEq(t, `{"text":"Hello world","usage":{"type":"duration","seconds":61}}`, recorder.Body.String())
}

func TestTranscribeRejectsBadOptionsAs400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeAudioTranscription}
	for name, tt := range map[string]struct {
		fields map[string]string
		format string
	}{
		"two audio sources":     {map[string]string{"audio_url": "https://example.com/a.mp3"}, "json"},
		"context is not JSON":   {map[string]string{"context": "{oops"}, "json"},
		"switch is not a bool":  {map[string]string{"enable_speaker_diarization": "yes"}, "json"},
		"diarized without them": {map[string]string{"enable_speaker_diarization": "false"}, "diarized_json"},
		"unsupported format":    {nil, "srt"},
		"hidden translation":    {map[string]string{"translation": `{"type":"one_way","target_language":"en"}`}, "text"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newTranscriptionContext(t, tt.fields)
			_, err := (&Adaptor{}).ConvertAudioRequest(c, info, dto.AudioRequest{ResponseFormat: tt.format})
			var apiErr *types.NewAPIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
		})
	}
}

// oggPage builds one Ogg page holding whole packets, with the granule position
// Soniox writes (sample rate units, not the 48 kHz Opus asks for).
func oggPage(granule uint64, packets ...[]byte) []byte {
	page := append([]byte("OggS\x00\x00"), binary.LittleEndian.AppendUint64(nil, granule)...)
	page = append(page, make([]byte, 12)...)
	page = append(page, byte(len(packets)))
	for _, packet := range packets {
		page = append(page, byte(len(packet)))
	}
	return append(page, bytes.Join(packets, nil)...)
}

func TestSpeechBillsRealAudioLength(t *testing.T) {
	gin.SetMode(gin.TestMode)
	packet := []byte{31 << 3, 1} // one 20 ms frame
	opus := append(oggPage(0, []byte("OpusHead")), oggPage(0, []byte("OpusTags"))...)
	for range 6 {
		opus = append(opus, oggPage(0, slices.Repeat([][]byte{packet}, 25)...)...)
	}
	// A streamed WAV declares the largest possible size.
	wav := append([]byte("RIFF\xff\xff\xff\xffWAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\xff\xff\xff\xff"), make([]byte, 3*16000)...)

	// 3 seconds each: 50 tokens at 1000 a minute.
	for name, tt := range map[string]struct {
		format string
		rate   int
		audio  []byte
	}{
		"pcm at a low rate": {"pcm", 8000, make([]byte, 3*16000)},
		"float pcm":         {"pcm_f32le", 24000, make([]byte, 3*96000)},
		"mulaw":             {"pcm_mulaw", 8000, make([]byte, 3*8000)},
		"streamed wav":      {"wav", 8000, wav},
		"opus":              {"opus", 24000, opus},
	} {
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(tt.audio))}
			info := &relaycommon.RelayInfo{}
			info.SetEstimatePromptTokens(12)
			usage := speechResponse(c, resp, info, tt.format, tt.rate)
			assert.Equal(t, 50, usage.CompletionTokens)
			assert.Equal(t, 62, usage.TotalTokens)
			assert.Equal(t, tt.audio, recorder.Body.Bytes())
		})
	}
}

// Audio cut off by the upstream must reach the client as a broken download.
func TestSpeechCutOffBreaksTheConnection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	usage := make(chan *dto.Usage, 1)
	engine := gin.New()
	engine.GET("/", func(c *gin.Context) {
		body := io.MultiReader(bytes.NewReader(make([]byte, 3*48000)), iotest.ErrReader(io.ErrUnexpectedEOF))
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(body)}
		usage <- speechResponse(c, resp, &relaycommon.RelayInfo{}, "pcm", 24000)
	})
	server := httptest.NewServer(engine)
	defer server.Close()
	resp, err := http.Get(server.URL)
	require.NoError(t, err)
	defer resp.Body.Close()
	_, err = io.ReadAll(resp.Body)
	require.Error(t, err)
	assert.Equal(t, 50, (<-usage).CompletionTokens, "the audio that was produced is billed")
}
