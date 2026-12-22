package common

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/binary"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// minimalWAV builds a valid 16-bit PCM mono WAV with the given number of sample frames.
func minimalWAV(sampleRate uint32, frames int) []byte {
	const numChannels = 1
	const bitsPerSample = 16
	dataSize := frames * numChannels * (bitsPerSample / 8)
	buf := &bytes.Buffer{}
	buf.WriteString("RIFF")
	binary.Write(buf, binary.LittleEndian, uint32(36+dataSize))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	binary.Write(buf, binary.LittleEndian, uint32(16))
	binary.Write(buf, binary.LittleEndian, uint16(1)) // PCM
	binary.Write(buf, binary.LittleEndian, uint16(numChannels))
	binary.Write(buf, binary.LittleEndian, sampleRate)
	byteRate := sampleRate * numChannels * (bitsPerSample / 8)
	binary.Write(buf, binary.LittleEndian, byteRate)
	binary.Write(buf, binary.LittleEndian, uint16(numChannels*(bitsPerSample/8)))
	binary.Write(buf, binary.LittleEndian, uint16(bitsPerSample))
	buf.WriteString("data")
	binary.Write(buf, binary.LittleEndian, uint32(dataSize))
	buf.Write(make([]byte, dataSize))
	return buf.Bytes()
}

func TestGetAudioDurationCaseInsensitiveExt(t *testing.T) {
	wav := minimalWAV(8000, 8000) // 1 second

	for _, ext := range []string{".wav", ".WAV", ".Wav"} {
		d, err := GetAudioDuration(context.Background(), bytes.NewReader(wav), ext)
		if err != nil {
			t.Fatalf("ext %q: unexpected error: %v", ext, err)
		}
		if d < 0.99 || d > 1.01 {
			t.Fatalf("ext %q: expected ~1s duration, got %v", ext, d)
		}
	}
}

func TestGetAudioDurationUppercaseNotUnsupported(t *testing.T) {
	_, err := GetAudioDuration(context.Background(), bytes.NewReader([]byte("not audio")), ".MP3")
	if err != nil && strings.Contains(err.Error(), "unsupported audio format") {
		t.Fatalf("uppercase extension rejected as unsupported: %v", err)
	}
}

// Encoders writing to a stream cannot go back to fill in the total length, so
// it must come from the frames. Both files are 3 seconds of ffmpeg silence.
func TestGetAudioDurationOfStreamedFiles(t *testing.T) {
	for ext, packed := range map[string]string{
		".flac": "H4sIAAAAAAACA+3azyvDcRzH8Q/7ms3vYTPzY/NzdlmjNmpz8eNkilJIqWHLj6L8LCFycJEDJ3HBxcVFrg4ObhJHKdEctBJKa7ev1+uo/APq/axvn0ff7+X7fn+v31g40q6UqtbWtXWcymw1vKlP9UeaUt5cnOHIYizg8zYGvI0+XxpuWHFFp0dnxqKzrb8ebiiXkiRJkiRJkiRJkiRJkiRJkiRJkiRJkiTp/6en/CZlACY7yDQNNIbIdP5McH5BGrLApxtSc4JDR2SGHWx+II0WcLOXzLSBHx7SFATNO6Q5BEaTZJYfvF8js5vASyOZ4wZbpshcF9hXROZ5wOcDMt8LbsfJgjnw7I60zINXp2ThKrjgIouWwdIBsngGPPST1nHws5u0RcCOa7IkBjZckvYu8NZBlobB4xHS0QnaEmRZG7i8S5b3c3k6WdED7m2RlYOgO590DoNdS6QrzuEnyKpXrsRCVr9z+H2yJsGVvJC1OoffJutSXMk3Wf/F4VdId5Ir0ciGR36sEz21YPKk63yhpuAPLNK36DAiAAA=",
		".m4a":  "H4sIAAAAAAACA61UzU7bQBCetQPlgBCHoPZApVQCiQso6U/UE8qRAxcErQTtxcnaioU3jnYnUdtDZfXMY3BB4hUqLj31AZC4cKvUx+jMOoa1CakKXXk9O7Ozu98339oAsBrh52Fs0jcAHrCl3lbD1y3yv6s0HQNAosZ9CaXm/7ZG2Oe2iXJW1e/AzObRggvUwTGNP+KxPdOfsbuNiX8+V3xQMg5o0FCyyms74/e7H9bZ7MtEFzMmHQ3czH3y5U4wkEnIOWJexYOIBstGlTZdk3l8VeowcuAtjnTSmIx/GuwmZL8aNNLJGZAQwR1KApZvoUI7NNJYSbIsW6fJGtmnnZUbOtvZHEXm6gvvf8E8jQSVGepd1AhOjkWOaBzk5Jue49fJ/1IpNOX0UsffUOPwE5cWtbUF8qpA3ZFEZnakQiwYvnDLTRLpYDhM3EWbcWIY9PoZpnzocxnYxXbz3WActZtbrfZWq9kk/5Qur9VDRX23pid0waweyHEP3ubxGs+veBOmGEmsQD5AzRfA4zDX/5zzIV/40H6oiMG1x9h7hP1Vi7C/BK/ZWRLPGk8e2mljOYU8c9udQb42nXwnj1nyUJBnWXYY/GNwTrBOE8r/i1D3YM0coYQj1GM08rP/yDVWkeYbu4dkRfnD9is/wyshRPn35V/ehLJJqPYtD1HxdPEdxn8AfjinnNcFAAA=",
	} {
		raw, err := base64.StdEncoding.DecodeString(packed)
		require.NoError(t, err)
		unzip, err := gzip.NewReader(bytes.NewReader(raw))
		require.NoError(t, err)
		audio, err := io.ReadAll(unzip)
		require.NoError(t, err)
		seconds, err := GetAudioDuration(context.Background(), bytes.NewReader(audio), ext)
		require.NoError(t, err)
		assert.InDelta(t, 3, seconds, 0.1, ext)
	}
}
