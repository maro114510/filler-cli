package cmd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testWAVHeader is written with binary.Write so each field keeps its width.
type testWAVHeader struct {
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

func writeTestWAV(t *testing.T, samples []int16) string {
	t.Helper()

	data := new(bytes.Buffer)
	if err := binary.Write(data, binary.LittleEndian, samples); err != nil {
		t.Fatalf("encode samples: %v", err)
	}

	out := new(bytes.Buffer)
	h := testWAVHeader{
		RIFF:       [4]byte{'R', 'I', 'F', 'F'},
		Size:       36 + fixtureLen(data.Len()),
		Wave:       [4]byte{'W', 'A', 'V', 'E'},
		Fmt:        [4]byte{'f', 'm', 't', ' '},
		FmtSize:    16,
		FormatTag:  1,
		Channels:   1,
		SampleRate: 16000,
		ByteRate:   32000,
		BlockAlign: 2,
		Bits:       16,
		Data:       [4]byte{'d', 'a', 't', 'a'},
		DataSize:   fixtureLen(data.Len()),
	}
	if err := binary.Write(out, binary.LittleEndian, h); err != nil {
		t.Fatalf("encode header: %v", err)
	}
	out.Write(data.Bytes())

	path := filepath.Join(t.TempDir(), "speech.wav")
	if err := os.WriteFile(path, out.Bytes(), 0600); err != nil {
		t.Fatalf("write WAV: %v", err)
	}
	return path
}

func runDoctorForTest(t *testing.T, path string) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	doctorCmd.SetOut(&buf)
	t.Cleanup(func() { doctorCmd.SetOut(nil) })
	err := doctorCmd.RunE(doctorCmd, []string{path})
	return buf.String(), err
}

func TestRunDoctor_UsableRecording(t *testing.T) {
	samples := make([]int16, 2*16000)
	for i := range samples {
		samples[i] = int16(math.Round(8000 * math.Sin(2*math.Pi*440*float64(i)/16000)))
	}

	out, err := runDoctorForTest(t, writeTestWAV(t, samples))
	if err != nil {
		t.Fatalf("runDoctor: %v", err)
	}
	if !strings.Contains(out, "Result: usable") {
		t.Errorf("output missing usable verdict:\n%s", out)
	}
}

func TestRunDoctor_FindingsReturnError(t *testing.T) {
	out, err := runDoctorForTest(t, writeTestWAV(t, make([]int16, 2*16000)))
	if !errors.Is(err, errFindings) {
		t.Fatalf("err = %v, want errFindings", err)
	}
	if !strings.Contains(out, "NO_SPEECH") {
		t.Errorf("output missing NO_SPEECH:\n%s", out)
	}
}

func TestRunDoctor_UnreadableFile(t *testing.T) {
	var stderr bytes.Buffer
	doctorCmd.SetErr(&stderr)
	t.Cleanup(func() { doctorCmd.SetErr(nil) })

	_, err := runDoctorForTest(t, filepath.Join(t.TempDir(), "missing.wav"))
	if err == nil || errors.Is(err, errFindings) {
		t.Fatalf("err = %v, want a read error", err)
	}
	if !strings.Contains(stderr.String(), "missing.wav") {
		t.Errorf("stderr does not name the file:\n%s", stderr.String())
	}
}
