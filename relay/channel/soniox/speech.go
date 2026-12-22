package soniox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

// speechResponse passes the audio on as it is generated and bills its length.
// A client that leaves early still pays for the audio Soniox produced.
func speechResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo, format string, sampleRate int) *dto.Usage {
	defer service.CloseResponseBodyGracefully(resp)
	for k, v := range resp.Header {
		if service.ShouldCopyUpstreamHeader(c, k, v) {
			c.Writer.Header().Set(k, v[0])
		}
	}
	c.Writer.WriteHeader(resp.StatusCode)

	var audio bytes.Buffer
	chunk := make([]byte, 32<<10)
	clientGone := false
	for {
		n, err := resp.Body.Read(chunk)
		if n > 0 {
			audio.Write(chunk[:n])
			if !clientGone {
				if _, writeErr := c.Writer.Write(chunk[:n]); writeErr != nil {
					clientGone = true
				} else {
					c.Writer.Flush()
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				logger.LogError(c, common.LogText("failed to read TTS response body: %v", err))
				// Break the connection, or the cut-off audio would look complete.
				if err := http.NewResponseController(c.Writer).SetWriteDeadline(time.Now()); err != nil {
					logger.LogError(c, common.LogText("failed to break the TTS response: %v", err))
				}
			}
			break
		}
	}

	usage := &dto.Usage{PromptTokens: info.GetEstimatePromptTokens()}
	usage.PromptTokensDetails.TextTokens = usage.PromptTokens
	seconds, err := speechSeconds(c.Request.Context(), audio.Bytes(), format, sampleRate)
	if err != nil || seconds <= 0 {
		// Same floor as the other speech channels: about one token per kilobyte.
		logger.LogWarn(c, common.LogText("failed to get audio duration: %v", err))
		usage.CompletionTokens = common.QuotaRound(math.Ceil(float64(audio.Len()) / 1000))
	} else {
		usage.CompletionTokens = common.QuotaRound(math.Ceil(seconds) / 60 * 1000)
	}
	usage.CompletionTokenDetails.AudioTokens = usage.CompletionTokens
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	return usage
}

// speechSeconds measures generated audio. Soniox writes containers to a
// stream, so their headers hold no usable total length.
func speechSeconds(ctx context.Context, audio []byte, format string, sampleRate int) (float64, error) {
	raw := func(bytesPerSample int) (float64, error) {
		return float64(len(audio)) / float64(sampleRate*bytesPerSample), nil
	}
	switch format {
	case "pcm", "pcm_s16le":
		return raw(2)
	case "pcm_f32le":
		return raw(4)
	case "pcm_mulaw", "pcm_alaw":
		return raw(1)
	case "wav":
		if i := bytes.Index(audio, []byte("data")); i >= 0 {
			audio = audio[min(i+8, len(audio)):]
		}
		return raw(2)
	case "opus":
		return oggOpusSeconds(audio), nil
	case "aac":
		return common.GetAudioDuration(ctx, bytes.NewReader(audio), ".m4a")
	case "":
		format = "mp3"
	}
	return common.GetAudioDuration(ctx, bytes.NewReader(audio), "."+format)
}

// oggOpusSeconds adds up the packet lengths (RFC 6716, section 3.1). Soniox
// counts Ogg granule positions at the sample rate instead of the required
// 48 kHz, so they read as half the length at its default rate.
func oggOpusSeconds(audio []byte) float64 {
	var ms float64
	packets := 0
	var packet []byte
	for len(audio) >= 27 && string(audio[:4]) == "OggS" {
		segments := int(audio[26])
		if len(audio) < 27+segments {
			break
		}
		lacing := audio[27 : 27+segments]
		audio = audio[27+segments:]
		for _, size := range lacing {
			if len(audio) < int(size) {
				return ms / 1000
			}
			packet = append(packet, audio[:size]...)
			audio = audio[size:]
			if size == 255 {
				continue
			}
			// The first two packets are the OpusHead and OpusTags headers.
			if packets++; packets > 2 {
				ms += opusPacketMs(packet)
			}
			packet = packet[:0]
		}
	}
	return ms / 1000
}

func opusPacketMs(packet []byte) float64 {
	if len(packet) == 0 {
		return 0
	}
	var frame float64
	switch config := packet[0] >> 3; {
	case config < 12:
		frame = []float64{10, 20, 40, 60}[config%4]
	case config < 16:
		frame = []float64{10, 20}[config%2]
	default:
		frame = []float64{2.5, 5, 10, 20}[config%4]
	}
	switch packet[0] & 3 {
	case 0:
		return frame
	case 1, 2:
		return 2 * frame
	default:
		if len(packet) < 2 {
			return 0
		}
		return float64(packet[1]&0x3f) * frame
	}
}
