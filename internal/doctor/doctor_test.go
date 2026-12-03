package doctor

import (
	"bytes"
	"encoding/binary"
	"math"
	"strings"
	"testing"
)

const testRate = 16000

// wavOpts overrides fields that the builder would otherwise derive.
type wavOpts struct {
	rate            uint32
	channels        uint16
	bits            uint16
	formatTag       uint16 // 0 = PCM (1)
	blockAlign      uint16 // 0 = channels*bits/8
	declaredDataLen uint32 // 0 = actual length
}

// wavHeader is written with binary.Write so that every field keeps its declared
// width in the fixture.
type wavHeader struct {
	RIFF       [4]byte
	Size       uint32
	Wave       [4]byte
	Fmt        [4]byte
	FmtSize    uint32
	FormatTag  uint16
	Channels   uint16
	SampleRate uint32
	ByteRate   uint32
	BlockAlign uint16
	Bits       uint16
	Data       [4]byte
	DataSize   uint32
}

func fixtureLen(n int) uint32 { return uint32(n) } //nolint:gosec // WAV fixtures are far smaller than 4 GiB

func buildWAV(t *testing.T, samples []int16, o wavOpts) []byte {
	t.Helper()
	if o.rate == 0 {
		o.rate = testRate
	}
	if o.channels == 0 {
		o.channels = 1
	}
	if o.bits == 0 {
		o.bits = 16
	}
	if o.formatTag == 0 {
		o.formatTag = 1
	}
	if o.blockAlign == 0 {
		o.blockAlign = o.channels * o.bits / 8
	}

	var data []byte
	buf := new(bytes.Buffer)
	if err := binary.Write(buf, binary.LittleEndian, samples); err != nil {
		t.Fatalf("encode samples: %v", err)
	}
	data = buf.Bytes()

	declared := fixtureLen(len(data))
	if o.declaredDataLen != 0 {
		declared = o.declaredDataLen
	}

	h := wavHeader{
		RIFF:       [4]byte{'R', 'I', 'F', 'F'},
		Size:       36 + fixtureLen(len(data)),
		Wave:       [4]byte{'W', 'A', 'V', 'E'},
		Fmt:        [4]byte{'f', 'm', 't', ' '},
		FmtSize:    16,
		FormatTag:  o.formatTag,
		Channels:   o.channels,
		SampleRate: o.rate,
		ByteRate:   o.rate * uint32(o.blockAlign),
		BlockAlign: o.blockAlign,
		Bits:       o.bits,
		Data:       [4]byte{'d', 'a', 't', 'a'},
		DataSize:   declared,
	}

	out := new(bytes.Buffer)
	if err := binary.Write(out, binary.LittleEndian, h); err != nil {
		t.Fatalf("encode header: %v", err)
	}
	out.Write(data)
	return out.Bytes()
}

func sine(frames, rate int, amp, freq float64) []int16 {
	out := make([]int16, frames)
	for i := range out {
		out[i] = int16(math.Round(amp * math.Sin(2*math.Pi*freq*float64(i)/float64(rate))))
	}
	return out
}

func silent(frames int) []int16 { return make([]int16, frames) }

func interleave(chs ...[]int16) []int16 {
	if len(chs) == 0 {
		return nil
	}
	frames := len(chs[0])
	out := make([]int16, 0, frames*len(chs))
	for i := 0; i < frames; i++ {
		for _, ch := range chs {
			out = append(out, ch[i])
		}
	}
	return out
}

func codes(r *Report) []string {
	out := make([]string, len(r.Findings))
	for i, f := range r.Findings {
		out[i] = f.Code
	}
	return out
}

func hasCode(r *Report, code string) bool {
	for _, f := range r.Findings {
		if f.Code == code {
			return true
		}
	}
	return false
}

func TestAnalyze_CleanWAV(t *testing.T) {
	wav := buildWAV(t, sine(2*testRate, testRate, 8000, 440), wavOpts{})
	rep, err := Analyze(wav, Options{})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if got := codes(rep); len(got) != 0 {
		t.Fatalf("unexpected findings: %v", got)
	}
	if !rep.Clean() {
		t.Error("Clean() = false, want true")
	}
	if rep.Verdict() != VerdictUsable {
		t.Errorf("Verdict() = %q, want %q", rep.Verdict(), VerdictUsable)
	}
	if math.Abs(rep.DurationSec-2.0) > 0.01 {
		t.Errorf("DurationSec = %v, want 2.0", rep.DurationSec)
	}
	if rep.Peak != 8000 {
		t.Errorf("Peak = %d, want 8000", rep.Peak)
	}
	if rep.Channels != 1 || rep.SampleRate != testRate || rep.BitsPerSample != 16 {
		t.Errorf("format = %d ch, %d Hz, %d bit", rep.Channels, rep.SampleRate, rep.BitsPerSample)
	}
}

func TestAnalyze_SecondChannelOnly(t *testing.T) {
	frames := 2 * testRate
	wav := buildWAV(t, interleave(silent(frames), sine(frames, testRate, 8000, 440)), wavOpts{channels: 2})
	rep, err := Analyze(wav, Options{})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if !hasCode(rep, CodeChannelSilent) {
		t.Fatalf("findings = %v, want %s", codes(rep), CodeChannelSilent)
	}
	if rep.Verdict() != VerdictRetake {
		t.Errorf("Verdict() = %q, want %q", rep.Verdict(), VerdictRetake)
	}
}

func TestAnalyze_LowLevel(t *testing.T) {
	wav := buildWAV(t, sine(2*testRate, testRate, 1200, 440), wavOpts{})
	rep, err := Analyze(wav, Options{})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if !hasCode(rep, CodeLowLevel) {
		t.Fatalf("findings = %v, want %s", codes(rep), CodeLowLevel)
	}
	if rep.Verdict() != VerdictCaution {
		t.Errorf("Verdict() = %q, want %q", rep.Verdict(), VerdictCaution)
	}
}

func TestAnalyze_Clipping(t *testing.T) {
	samples := sine(2*testRate, testRate, 3000, 440)
	for i := 0; i < len(samples); i += 10 {
		samples[i] = 32767
	}
	wav := buildWAV(t, samples, wavOpts{})
	rep, err := Analyze(wav, Options{})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if !hasCode(rep, CodeClipping) {
		t.Fatalf("findings = %v, want %s", codes(rep), CodeClipping)
	}
	if rep.ClippingRatio < 0.09 {
		t.Errorf("ClippingRatio = %v, want about 0.1", rep.ClippingRatio)
	}
}

func TestAnalyze_AllSilent(t *testing.T) {
	wav := buildWAV(t, silent(2*testRate), wavOpts{})
	rep, err := Analyze(wav, Options{})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if !hasCode(rep, CodeNoSpeech) {
		t.Fatalf("findings = %v, want %s", codes(rep), CodeNoSpeech)
	}
	if rep.Verdict() != VerdictRetake {
		t.Errorf("Verdict() = %q, want %q", rep.Verdict(), VerdictRetake)
	}
}

func TestAnalyze_SampleRateMismatch(t *testing.T) {
	wav := buildWAV(t, sine(2*8000, 8000, 8000, 440), wavOpts{rate: 8000})
	rep, err := Analyze(wav, Options{SampleRate: 16000})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if !hasCode(rep, CodeSampleRateMismatch) {
		t.Fatalf("findings = %v, want %s", codes(rep), CodeSampleRateMismatch)
	}
	if rep.SampleRate != 8000 {
		t.Errorf("SampleRate = %d, want 8000 (header value)", rep.SampleRate)
	}
	if math.Abs(rep.DurationSec-2.0) > 0.01 {
		t.Errorf("DurationSec = %v, want 2.0", rep.DurationSec)
	}
}

func TestAnalyze_TruncatedData(t *testing.T) {
	wav := buildWAV(t, sine(testRate, testRate, 8000, 440), wavOpts{declaredDataLen: 2*testRate*2 + 1000})
	rep, err := Analyze(wav, Options{})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if !hasCode(rep, CodeDataTruncated) {
		t.Fatalf("findings = %v, want %s", codes(rep), CodeDataTruncated)
	}
}

func TestAnalyze_FloatFormatUnsupported(t *testing.T) {
	wav := buildWAV(t, sine(testRate, testRate, 8000, 440), wavOpts{formatTag: 3})
	rep, err := Analyze(wav, Options{})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if !hasCode(rep, CodeFormatUnsupported) {
		t.Fatalf("findings = %v, want %s", codes(rep), CodeFormatUnsupported)
	}
}

func TestAnalyze_BlockAlignMismatch(t *testing.T) {
	wav := buildWAV(t, sine(testRate, testRate, 8000, 440), wavOpts{channels: 2, blockAlign: 2})
	rep, err := Analyze(wav, Options{})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if !hasCode(rep, CodeBlockAlign) {
		t.Fatalf("findings = %v, want %s", codes(rep), CodeBlockAlign)
	}
}

func TestAnalyze_HeaderlessPCM(t *testing.T) {
	samples := sine(2*testRate, testRate, 8000, 440)
	buf := new(bytes.Buffer)
	if err := binary.Write(buf, binary.LittleEndian, samples); err != nil {
		t.Fatalf("encode samples: %v", err)
	}
	rep, err := Analyze(buf.Bytes(), Options{PCM: true, SampleRate: testRate, Channels: 1, Bits: 16})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if got := codes(rep); len(got) != 0 {
		t.Fatalf("unexpected findings: %v", got)
	}
	if rep.Format != FormatPCM {
		t.Errorf("Format = %q, want %q", rep.Format, FormatPCM)
	}
	if math.Abs(rep.DurationSec-2.0) > 0.01 {
		t.Errorf("DurationSec = %v, want 2.0", rep.DurationSec)
	}
}

func TestAnalyze_NotWAV(t *testing.T) {
	if _, err := Analyze([]byte("ID3\x04\x00\x00"), Options{}); err == nil {
		t.Fatal("expected error for non-WAV input, got nil")
	}
}

func TestFormat_CleanAndRetake(t *testing.T) {
	clean, err := Analyze(buildWAV(t, sine(2*testRate, testRate, 8000, 440), wavOpts{}), Options{})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	clean.Path = "speech.wav"
	out := Format(clean)
	for _, want := range []string{"speech.wav", "Format: WAV, 16000 Hz, 16-bit, mono", "Result: usable"} {
		if !strings.Contains(out, want) {
			t.Errorf("Format() missing %q:\n%s", want, out)
		}
	}

	retake, err := Analyze(buildWAV(t, silent(2*testRate), wavOpts{}), Options{})
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	out = Format(retake)
	for _, want := range []string{CodeNoSpeech, "Result: retake"} {
		if !strings.Contains(out, want) {
			t.Errorf("Format() missing %q:\n%s", want, out)
		}
	}
}
