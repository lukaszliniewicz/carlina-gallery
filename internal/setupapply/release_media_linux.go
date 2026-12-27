//go:build linux

package setupapply

import (
	"context"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
)

const candidateMediaQuickTimeout = 2 * time.Minute

// releaseMediaConfig is the narrow activation seam around the fixed quick
// codec qualification. It accepts no command, path, suite, or report input
// from callers; tests may replace only the complete probe function.
type releaseMediaConfig struct {
	probe       func(context.Context, media.DoctorOptions) media.DoctorReport
	headerProbe func(context.Context, string) bool
	timeout     time.Duration
}

func productionReleaseMediaConfig() releaseMediaConfig {
	return releaseMediaConfig{probe: media.ProbeCodecsIsolated, headerProbe: media.VIPSHeaderHealthyIsolated, timeout: candidateMediaQuickTimeout}
}

func qualifyCandidateMedia(ctx context.Context, plan InitialPlan, config releaseMediaConfig) error {
	if err := validateRuntimePlan(plan); err != nil {
		return ErrInvalidInput
	}
	if ctx == nil || ctx.Err() != nil || config.probe == nil || config.headerProbe == nil || config.timeout <= 0 {
		return ErrUnavailable
	}
	commands, err := runtimecontract.QualifiedMediaStackCommands(plan.Authority.Installation)
	if err != nil {
		return ErrInvalidInput
	}
	probeContext, cancel := context.WithTimeout(ctx, config.timeout)
	defer cancel()
	if !config.headerProbe(probeContext, commands.VIPSHeader) || probeContext.Err() != nil {
		return ErrUnavailable
	}
	report := config.probe(probeContext, media.DoctorOptions{
		VIPSCommand:               commands.VIPS,
		LibRawCapabilitiesCommand: commands.LibRawCapabilities,
		Timeout:                   config.timeout,
		Suite:                     media.DoctorSuiteQuick,
	})
	if probeContext.Err() != nil || !report.Healthy() || report.LibRaw.CaptureMetadataContract != media.RawCaptureMetadataContract {
		return ErrUnavailable
	}
	return nil
}
