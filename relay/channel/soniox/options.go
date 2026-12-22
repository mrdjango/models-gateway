package soniox

import (
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
)

const formatDiarizedJSON = "diarized_json"

// speechOptions are the speech fields Soniox adds to the OpenAI contract.
type speechOptions struct {
	SampleRate    *int  `json:"sample_rate"`
	Bitrate       *int  `json:"bitrate"`
	ReduceSilence *bool `json:"reduce_silence"`
}

type contextItem struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type contextTerm struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

type transcriptionContext struct {
	General          []contextItem `json:"general,omitempty"`
	Text             string        `json:"text,omitempty"`
	Terms            []string      `json:"terms,omitempty"`
	TranslationTerms []contextTerm `json:"translation_terms,omitempty"`
}

type transcriptionTranslation struct {
	Type           string `json:"type"`
	TargetLanguage string `json:"target_language,omitempty"`
	LanguageA      string `json:"language_a,omitempty"`
	LanguageB      string `json:"language_b,omitempty"`
}

// transcriptionOptions are the transcription fields beyond file, model and
// response_format. JSON bodies carry them natively; multipart bodies carry
// objects as JSON strings.
type transcriptionOptions struct {
	AudioURL                     string                    `json:"audio_url"`
	Prompt                       string                    `json:"prompt"`
	LanguageHints                []string                  `json:"language_hints"`
	LanguageHintsStrict          *bool                     `json:"language_hints_strict"`
	EnableSpeakerDiarization     *bool                     `json:"enable_speaker_diarization"`
	EnableLanguageIdentification *bool                     `json:"enable_language_identification"`
	Context                      *transcriptionContext     `json:"context"`
	Translation                  *transcriptionTranslation `json:"translation"`
}

func badRequest(err error) error {
	return types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
}

func parseTranscriptionOptions(c *gin.Context, request dto.AudioRequest) (*transcriptionOptions, error) {
	opts := &transcriptionOptions{}
	var language string
	hasFile := false
	if strings.HasPrefix(c.Request.Header.Get("Content-Type"), gin.MIMEJSON) {
		if err := common.UnmarshalBodyReusable(c, opts); err != nil {
			return nil, err
		}
		// Language arrives as raw JSON (`"fa"`); anything but a string is ignored.
		_ = common.Unmarshal(request.Language, &language)
	} else {
		form, err := common.ParseMultipartFormReusable(c)
		if err != nil {
			return nil, fmt.Errorf("error parsing multipart form: %w", err)
		}
		if err := opts.readForm(form); err != nil {
			return nil, err
		}
		language = firstFormValue(form, "language")
		hasFile = len(form.File["file"]) > 0
	}

	sources := 0
	for _, present := range []bool{hasFile, request.InputAudio != nil, opts.AudioURL != ""} {
		if present {
			sources++
		}
	}
	if sources != 1 {
		return nil, errors.New("send exactly one of file, input_audio or audio_url")
	}
	if language = strings.TrimSpace(language); language != "" && !slices.Contains(opts.LanguageHints, language) {
		opts.LanguageHints = append([]string{language}, opts.LanguageHints...)
	}
	if request.ResponseFormat == "text" && opts.Translation != nil {
		return nil, errors.New("response_format text cannot show a translation; use json, verbose_json or diarized_json")
	}
	if request.ResponseFormat == formatDiarizedJSON {
		if opts.EnableSpeakerDiarization != nil && !*opts.EnableSpeakerDiarization {
			return nil, errors.New("response_format diarized_json needs enable_speaker_diarization")
		}
		opts.EnableSpeakerDiarization = new(true)
	}
	return opts, nil
}

func (o *transcriptionOptions) readForm(form *multipart.Form) error {
	o.AudioURL = strings.TrimSpace(firstFormValue(form, "audio_url"))
	o.Prompt = firstFormValue(form, "prompt")

	// Repeated fields (SDKs name them language_hints[]) or one JSON array.
	hints := append(form.Value["language_hints[]"], form.Value["language_hints"]...)
	if len(hints) == 1 && strings.HasPrefix(strings.TrimSpace(hints[0]), "[") {
		if err := common.UnmarshalJsonStr(hints[0], &o.LanguageHints); err != nil {
			return errors.New("language_hints must be a list of language codes")
		}
	} else {
		o.LanguageHints = hints
	}

	for key, target := range map[string]any{
		"language_hints_strict":          &o.LanguageHintsStrict,
		"enable_speaker_diarization":     &o.EnableSpeakerDiarization,
		"enable_language_identification": &o.EnableLanguageIdentification,
		"context":                        &o.Context,
		"translation":                    &o.Translation,
	} {
		value := strings.TrimSpace(firstFormValue(form, key))
		if value == "" {
			continue
		}
		// A form field has no JSON type, so context may be plain text here.
		if key == "context" && !strings.HasPrefix(value, "{") {
			o.Context = &transcriptionContext{Text: value}
			continue
		}
		if err := common.UnmarshalJsonStr(value, target); err != nil {
			return fmt.Errorf("%s is not valid: send true or false for switches and a JSON object for context and translation", key)
		}
	}
	return nil
}

// UnmarshalJSON also accepts a plain string, which is the text section.
func (t *transcriptionContext) UnmarshalJSON(data []byte) error {
	if common.GetJsonType(json.RawMessage(data)) == "string" {
		return common.Unmarshal(data, &t.Text)
	}
	type plain transcriptionContext
	return common.Unmarshal(data, (*plain)(t))
}

// wantsSegments reports whether a feature was asked for whose result only
// segments can show. Other responses keep their plain shape.
func (o *transcriptionOptions) wantsSegments() bool {
	on := func(flag *bool) bool { return flag != nil && *flag }
	return on(o.EnableSpeakerDiarization) || on(o.EnableLanguageIdentification) || o.Translation != nil
}

func (o *transcriptionOptions) upstreamContext() *transcriptionContext {
	prompt := strings.TrimSpace(o.Prompt)
	if prompt == "" {
		return o.Context
	}
	merged := transcriptionContext{}
	if o.Context != nil {
		merged = *o.Context
	}
	merged.Text = strings.TrimSpace(prompt + "\n" + merged.Text)
	return &merged
}

// extraAudioTokens is the text Soniox bills on top of plain transcription, in
// audio tokens: the translation and the context, which prompt is part of upstream.
func (o *transcriptionOptions) extraAudioTokens(tokens []sonioxToken) float64 {
	extra := 0.0
	for _, token := range tokens {
		if token.translated() {
			extra += audioTokensPerTranslatedToken
		}
	}
	sent := o.upstreamContext()
	if sent == nil {
		return extra
	}
	chars := utf8.RuneCountInString(sent.Text)
	for _, item := range sent.General {
		chars += utf8.RuneCountInString(item.Key) + utf8.RuneCountInString(item.Value)
	}
	for _, term := range sent.Terms {
		chars += utf8.RuneCountInString(term)
	}
	for _, term := range sent.TranslationTerms {
		chars += utf8.RuneCountInString(term.Source) + utf8.RuneCountInString(term.Target)
	}
	return extra + float64(max(chars-freeContextChars, 0))*audioTokensPerContextChar
}
