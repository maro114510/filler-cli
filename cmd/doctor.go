package cmd

import (
	"errors"
	"fmt"

	"github.com/maro114510/filler-cli/internal/doctor"
	"github.com/spf13/cobra"
)

var (
	doctorPCM        bool
	doctorSampleRate int
	doctorChannels   int
	doctorBits       int
)

// errFindings makes the command exit non-zero without printing a second
// summary: the report already states what needs attention.
var errFindings = errors.New("recording requires attention")

var doctorCmd = &cobra.Command{
	Use:   "doctor <audio-file>",
	Short: "Check a recording for conditions that produce an empty recognition result",
	Long: `Check a recording before sending it to AmiVoice.

The command reads a WAV file, or headerless 16-bit PCM with --pcm, and reports
the conditions that make recognition return nothing: a silent first channel, a
header that contradicts the samples, a level below the 16-bit guideline,
clipping, and audio without speech. It never calls the API and needs no key.

Exit status is 0 when the recording is usable and 1 when any finding is raised,
so the command can gate a recording in a script.`,
	Args: cobra.ExactArgs(1),
	RunE: runDoctor,
}

func runDoctor(cmd *cobra.Command, args []string) error {
	rep, err := doctor.AnalyzeFile(args[0], doctor.Options{
		PCM:        doctorPCM,
		SampleRate: doctorSampleRate,
		Channels:   doctorChannels,
		Bits:       doctorBits,
	})
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Error: %v\n", err)
		return fmt.Errorf("doctor: %w", err)
	}

	if _, err := fmt.Fprint(cmd.OutOrStdout(), doctor.Format(rep)); err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	if !rep.Clean() {
		return errFindings
	}
	return nil
}

func init() {
	rootCmd.AddCommand(doctorCmd)
	doctorCmd.Flags().BoolVar(&doctorPCM, "pcm", false, "treat the input as headerless 16-bit PCM")
	doctorCmd.Flags().IntVar(&doctorSampleRate, "sample-rate", 0, "declared sample rate in Hz; compared with a WAV header, required meaning for --pcm")
	doctorCmd.Flags().IntVar(&doctorChannels, "channels", 1, "channel count for --pcm")
	doctorCmd.Flags().IntVar(&doctorBits, "bits", 16, "bits per sample for --pcm")
	doctorCmd.SilenceUsage = true
	doctorCmd.SilenceErrors = true
}
