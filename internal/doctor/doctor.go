// Package doctor diagnoses a recording before it is sent to AmiVoice.
// It reports conditions that make the API return an empty result, such as a
// silent first channel, a header that contradicts the samples, a level that is
// too low, clipping, and audio without any speech-like interval.
package doctor

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"strings"
)

// Supported input formats and analysis thresholds.
const (
	// FormatWAV is a RIFF/WAVE file; FormatPCM is headerless 16-bit PCM.
	FormatWAV = "WAV"
	FormatPCM = "PCM"

	// peakGuideline is the 16-bit amplitude the AmiVoice manual names as a
	// starting point for speech input.
	peakGuideline = 3000
	// clippingRatioLimit is the share of full-scale samples treated as
	// distortion rather than an occasional transient.
	clippingRatioLimit = 0.01
	// speechFrameSec is the window used for short-term level detection.
	speechFrameSec = 0.1
	// speechThresholdDBFS is the short-term level above which a window counts
	// as speech-like.
	speechThresholdDBFS = -45.0
	// minSpeechRatio is the share of speech-like windows below which the whole
	// recording is reported as having no usable speech.
	minSpeechRatio = 0.05
	// channelSilentDBFS and channelActiveDBFS separate a dead channel from a
	// live one when detecting right-channel-only recordings.
	channelSilentDBFS = -50.0
	channelActiveDBFS = -40.0
	// dbfsFloor keeps silent channels comparable instead of returning -Inf.
	dbfsFloor = -100.0
	// pcmBits is the only sample width analysed; other widths are reported and
	// skipped rather than decoded incorrectly.
	pcmBits = 16
	// pcmSampleBytes is the byte width of one 16-bit sample.
	pcmSampleBytes = 2
	// fullScale is the largest positive magnitude a 16-bit sample can hold.
	fullScale = 32767
	// defaultPCMRate and defaultPCMChannels describe 16 kHz mono PCM, which is
	// the format AmiVoice examples use when no header is present.
	defaultPCMRate     = 16000
	defaultPCMChannels = 1
)

// Finding codes. Each one names a condition a caller can test for.
const (
	CodeChannelSilent      = "CHANNEL_SILENT"
	CodeLowLevel           = "LOW_LEVEL"
	CodeClipping           = "CLIPPING"
	CodeNoSpeech           = "NO_SPEECH"
	CodeSampleRateMismatch = "SAMPLE_RATE_MISMATCH"
	CodeDataTruncated      = "DATA_TRUNCATED"
	CodeDataSizeUnknown    = "DATA_SIZE_UNKNOWN"
	CodeFormatUnsupported  = "FORMAT_UNSUPPORTED"
	CodeBlockAlign         = "BLOCK_ALIGN_MISMATCH"
	CodeChannelsUnexpected = "CHANNELS_UNSUPPORTED"
)

// Severity separates conditions that must be fixed from advice.
type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Verdict is the three-level judgement shown to the caller.
type Verdict string

const (
	VerdictUsable  Verdict = "usable"
	VerdictCaution Verdict = "caution"
	VerdictRetake  Verdict = "retake"
)

// Options describe the input when it has no header to read.
type Options struct {
	// PCM treats the input as headerless 16-bit PCM. Without it, input must be
	// a RIFF/WAVE file.
	PCM bool
	// SampleRate is the rate the caller believes the audio has. When it is set
	// for a WAV file and differs from the header, the mismatch is reported.
	SampleRate int
	// Channels and Bits are used only for headerless PCM.
	Channels int
	Bits     int
}

// Finding is one diagnosed condition.
type Finding struct {
	Code       string
	Severity   Severity
	Message    string
	Suggestion string
}

// Report holds the measured properties of one recording and its findings.
type Report struct {
	Path          string
	Format        string
	SampleRate    int
	Channels      int
	BitsPerSample int
	DurationSec   float64
	// Peak is the largest absolute sample across all channels.
	Peak int
	// RMSDBFS is the level of the first channel, which AmiVoice recognises by
	// default, relative to full scale.
	RMSDBFS float64
	// ClippingRatio is the share of full-scale samples across all channels.
	ClippingRatio float64
	// SpeechRatio is the share of first-channel windows above the speech level.
	SpeechRatio float64
	Findings    []Finding
}

// Clean reports whether no finding of any severity was raised.
func (r *Report) Clean() bool { return len(r.Findings) == 0 }

// Verdict reduces the findings to the three-level judgement.
func (r *Report) Verdict() Verdict {
	switch {
	case len(r.Findings) == 0:
		return VerdictUsable
	case r.count(SeverityError) > 0:
		return VerdictRetake
	default:
		return VerdictCaution
	}
}

func (r *Report) count(s Severity) int {
	n := 0
	for _, f := range r.Findings {
		if f.Severity == s {
			n++
		}
	}
	return n
}

func (r *Report) add(code string, severity Severity, message, suggestion string) {
	r.Findings = append(r.Findings, Finding{
		Code:       code,
		Severity:   severity,
		Message:    message,
		Suggestion: suggestion,
	})
}

// AnalyzeFile reads path and diagnoses it.
func AnalyzeFile(path string, opts Options) (*Report, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the path is the file the caller asked to diagnose
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	rep, err := Analyze(data, opts)
	if err != nil {
		return nil, err
	}
	rep.Path = path
	return rep, nil
}

// Analyze diagnoses audio bytes. The returned error is for input that cannot be
// read at all; conditions that merely make recognition fail are findings.
func Analyze(data []byte, opts Options) (*Report, error) {
	if opts.PCM {
		return analyzePCM(data, opts)
	}
	return analyzeWAV(data, opts)
}

func newReport(format string, rate, channels, bits int) *Report {
	return &Report{
		Format:        format,
		SampleRate:    rate,
		Channels:      channels,
		BitsPerSample: bits,
	}
}

func analyzePCM(data []byte, opts Options) (*Report, error) {
	rate := opts.SampleRate
	if rate <= 0 {
		rate = defaultPCMRate
	}
	channels := opts.Channels
	if channels <= 0 {
		channels = defaultPCMChannels
	}
	bits := opts.Bits
	if bits <= 0 {
		bits = pcmBits
	}

	rep := newReport(FormatPCM, rate, channels, bits)
	if !validateFormat(rep) {
		return rep, nil
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("doctor: input is empty")
	}
	measure(rep, data)
	return rep, nil
}

// wavInfo is the sum of the fmt and data chunks.
type wavInfo struct {
	formatTag  uint16
	channels   int
	rate       int
	blockAlign int
	bits       int
	dataOffset int
	dataLen    int
}

func analyzeWAV(data []byte, opts Options) (*Report, error) {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, fmt.Errorf("doctor: not a WAV file; pass --pcm for headerless PCM")
	}

	info, err := parseWAV(data)
	if err != nil {
		return nil, err
	}

	rep := newReport(FormatWAV, info.rate, info.channels, info.bits)
	if info.formatTag != 1 {
		rep.add(CodeFormatUnsupported, SeverityError,
			fmt.Sprintf("header audio format %d is not PCM; samples cannot be analysed", info.formatTag),
			"Convert the audio to 16-bit PCM, for example with ffmpeg -c:a pcm_s16le.")
		return rep, nil
	}
	if opts.SampleRate > 0 && opts.SampleRate != info.rate {
		rep.add(CodeSampleRateMismatch, SeverityError,
			fmt.Sprintf("header declares %d Hz but %d Hz was given", info.rate, opts.SampleRate),
			"Convert the audio to the declared rate, or fix the header, before sending.")
	}
	if info.blockAlign != info.channels*info.bits/8 {
		rep.add(CodeBlockAlign, SeverityWarning,
			fmt.Sprintf("block align is %d but %d channels at %d bits imply %d",
				info.blockAlign, info.channels, info.bits, info.channels*info.bits/8),
			"Re-export the WAV so the header matches the samples.")
	}
	if !validateFormat(rep) {
		return rep, nil
	}

	pcm := data[info.dataOffset:]
	switch {
	case info.dataLen == 0:
		rep.add(CodeDataSizeUnknown, SeverityWarning,
			"the data chunk declares zero bytes; the rest of the file is analysed",
			"Re-export the WAV if the recording was written while streaming.")
	case info.dataLen > len(pcm):
		rep.add(CodeDataTruncated, SeverityError,
			fmt.Sprintf("the header declares %d bytes of audio but only %d are present", info.dataLen, len(pcm)),
			"Re-export or re-copy the file; it is incomplete.")
	default:
		pcm = pcm[:info.dataLen]
	}
	if len(pcm) == 0 {
		return nil, fmt.Errorf("doctor: WAV file has no audio samples")
	}
	measure(rep, pcm)
	return rep, nil
}

func parseWAV(data []byte) (*wavInfo, error) {
	info := &wavInfo{}
	haveFmt, haveData := false, false

	for off := 12; off+8 <= len(data); {
		id := string(data[off : off+4])
		size := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		body := off + 8
		if size < 0 || body+size > len(data) {
			// A chunk may legitimately claim more than the file holds only for
			// the data chunk, which is reported as truncation below.
			if id != "data" {
				break
			}
			size = len(data) - body
			if size < 0 {
				size = 0
			}
		}

		switch id {
		case "fmt ":
			if size < 16 {
				return nil, fmt.Errorf("doctor: WAV fmt chunk is too short")
			}
			info.formatTag = binary.LittleEndian.Uint16(data[body : body+2])
			info.channels = int(binary.LittleEndian.Uint16(data[body+2 : body+4]))
			info.rate = int(binary.LittleEndian.Uint32(data[body+4 : body+8]))
			info.blockAlign = int(binary.LittleEndian.Uint16(data[body+12 : body+14]))
			info.bits = int(binary.LittleEndian.Uint16(data[body+14 : body+16]))
			haveFmt = true
		case "data":
			info.dataOffset = body
			info.dataLen = int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
			haveData = true
		}

		off = body + size
		if size%2 == 1 {
			off++
		}
		if haveFmt && haveData {
			break
		}
	}

	if !haveFmt {
		return nil, fmt.Errorf("doctor: WAV file has no fmt chunk")
	}
	if !haveData {
		return nil, fmt.Errorf("doctor: WAV file has no data chunk")
	}
	return info, nil
}

// validateFormat reports formats the analyser cannot decode and tells the
// caller whether sample analysis can proceed.
func validateFormat(rep *Report) bool {
	ok := true
	if rep.Channels != 1 && rep.Channels != 2 {
		rep.add(CodeChannelsUnexpected, SeverityError,
			fmt.Sprintf("%d channels are present; AmiVoice recognises up to two", rep.Channels),
			"Mix down to mono, or send one channel at a time.")
		ok = false
	}
	if rep.BitsPerSample != pcmBits {
		rep.add(CodeFormatUnsupported, SeverityError,
			fmt.Sprintf("%d-bit samples are not analysable; only 16-bit PCM is supported", rep.BitsPerSample),
			"Convert the audio to 16-bit PCM, for example with ffmpeg -c:a pcm_s16le.")
		ok = false
	}
	if rep.Format == FormatWAV && rep.SampleRate <= 0 {
		rep.add(CodeFormatUnsupported, SeverityError,
			"the header declares no sample rate",
			"Re-export the WAV with a sample rate in the header.")
		ok = false
	}
	return ok
}

func measure(rep *Report, pcm []byte) {
	frameSize := rep.Channels * pcmSampleBytes
	frames := len(pcm) / frameSize
	if frames == 0 {
		return
	}
	rep.DurationSec = float64(frames) / float64(rep.SampleRate)

	peak := make([]int, rep.Channels)
	sumSquares := make([]float64, rep.Channels)
	clipped := 0
	for i := 0; i < frames; i++ {
		for ch := 0; ch < rep.Channels; ch++ {
			// A 16-bit PCM sample is a two's-complement signed value; the
			// conversion is the decode step, not an arithmetic overflow.
			v := int(int16(binary.LittleEndian.Uint16(pcm[(i*rep.Channels+ch)*pcmSampleBytes:]))) //nolint:gosec // decode 16-bit PCM sample
			a := v
			if a < 0 {
				a = -a
			}
			if a > peak[ch] {
				peak[ch] = a
			}
			sumSquares[ch] += float64(v) * float64(v)
			if a >= fullScale {
				clipped++
			}
		}
	}

	for _, p := range peak {
		if p > rep.Peak {
			rep.Peak = p
		}
	}
	rep.RMSDBFS = dbfs(math.Sqrt(sumSquares[0] / float64(frames)))
	rep.ClippingRatio = float64(clipped) / float64(frames*rep.Channels)

	rep.SpeechRatio = speechRatio(pcm, rep.SampleRate, rep.Channels, frames)

	if rep.Channels == 2 {
		left := dbfs(math.Sqrt(sumSquares[0] / float64(frames)))
		right := dbfs(math.Sqrt(sumSquares[1] / float64(frames)))
		if left < channelSilentDBFS && right > channelActiveDBFS {
			rep.add(CodeChannelSilent, SeverityError,
				fmt.Sprintf("channel 1 is silent (%.0f dBFS) but channel 2 has signal (%.0f dBFS)", left, right),
				"Set audioFilterProperties=selectedChannel=1, or split the channels and send the active one.")
		}
	}

	if rep.Peak < peakGuideline {
		rep.add(CodeLowLevel, SeverityWarning,
			fmt.Sprintf("peak %d is below the %d guideline for 16-bit input", rep.Peak, peakGuideline),
			"Move closer to the microphone or raise the input gain before recording again.")
	}
	if rep.ClippingRatio >= clippingRatioLimit {
		rep.add(CodeClipping, SeverityWarning,
			fmt.Sprintf("%.1f%% of samples are at full scale", rep.ClippingRatio*100),
			"Lower the input gain; distorted samples reduce recognition accuracy.")
	}
	if rep.SpeechRatio < minSpeechRatio {
		rep.add(CodeNoSpeech, SeverityError,
			fmt.Sprintf("only %.1f%% of the audio is above the speech level", rep.SpeechRatio*100),
			"Check that the microphone captured the speech, or record again closer to the speaker.")
	}
}

// speechRatio is the share of windows whose short-term RMS is above the speech
// threshold on the first channel, the one AmiVoice recognises by default.
func speechRatio(pcm []byte, rate, channels, frames int) float64 {
	if rate <= 0 || channels < 1 {
		return 0
	}
	window := int(float64(rate) * speechFrameSec)
	if window < 1 {
		window = 1
	}

	var windows, speech int
	for start := 0; start < frames; start += window {
		end := start + window
		if end > frames {
			end = frames
		}
		var sum float64
		for i := start; i < end; i++ {
			v := int(int16(binary.LittleEndian.Uint16(pcm[i*channels*pcmSampleBytes:]))) //nolint:gosec // decode 16-bit PCM sample
			sum += float64(v) * float64(v)
		}
		n := end - start
		if dbfs(math.Sqrt(sum/float64(n))) > speechThresholdDBFS {
			speech++
		}
		windows++
	}
	if windows == 0 {
		return 0
	}
	return float64(speech) / float64(windows)
}

func dbfs(rms float64) float64 {
	if rms <= 0 {
		return dbfsFloor
	}
	v := 20 * math.Log10(rms/32768.0)
	if v < dbfsFloor {
		return dbfsFloor
	}
	return v
}

// Format renders the report for a terminal reader.
func Format(r *Report) string {
	var b strings.Builder
	if r.Path != "" {
		fmt.Fprintf(&b, "# Recording Doctor: %s\n\n", r.Path)
	} else {
		b.WriteString("# Recording Doctor\n\n")
	}
	fmt.Fprintf(&b, "Format: %s, %d Hz, %d-bit, %s\n", r.Format, r.SampleRate, r.BitsPerSample, channelLabel(r.Channels))
	fmt.Fprintf(&b, "Duration: %.2f s\n", r.DurationSec)
	fmt.Fprintf(&b, "Peak: %d / %d\n", r.Peak, fullScale)
	fmt.Fprintf(&b, "RMS: %.1f dBFS\n", r.RMSDBFS)
	fmt.Fprintf(&b, "Clipping: %.2f%%\n", r.ClippingRatio*100)
	fmt.Fprintf(&b, "Speech-like: %.1f%% of frames\n", r.SpeechRatio*100)

	if len(r.Findings) == 0 {
		b.WriteString("\nFindings: none\n")
	} else {
		b.WriteString("\nFindings:\n")
		for _, f := range r.Findings {
			fmt.Fprintf(&b, "- [%s] %s: %s\n", f.Severity, f.Code, f.Message)
			if f.Suggestion != "" {
				fmt.Fprintf(&b, "  %s\n", f.Suggestion)
			}
		}
	}
	fmt.Fprintf(&b, "\nResult: %s\n", r.Verdict())
	return b.String()
}

func channelLabel(channels int) string {
	switch channels {
	case 1:
		return "mono"
	case 2:
		return "stereo"
	default:
		return fmt.Sprintf("%d channels", channels)
	}
}
