//go:build linux

package setupapply

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimecontract"
)

func TestQualifyCandidateMediaUsesExactQuickWrapperContract(t *testing.T) {
	plan := releaseContractPlan(t)
	called := false
	config := releaseMediaConfig{
		timeout: 17 * time.Second,
		headerProbe: func(ctx context.Context, command string) bool {
			if _, deadline := ctx.Deadline(); !deadline || command != "/opt/carlina-media-stack/prefix/"+runtimecontract.MediaStackIdentity+"/bin/carlina-vipsheader" {
				t.Fatalf("vipsheader context/path = deadline %v command %q", deadline, command)
			}
			return true
		},
		probe: func(ctx context.Context, options media.DoctorOptions) media.DoctorReport {
			called = true
			if _, deadline := ctx.Deadline(); !deadline {
				t.Fatal("media probe context has no deadline")
			}
			prefix := "/opt/carlina-media-stack/prefix/" + runtimecontract.MediaStackIdentity + "/bin/"
			if options.VIPSCommand != prefix+"carlina-vips" || options.LibRawCapabilitiesCommand != prefix+"carlina-libraw-capabilities" ||
				options.Suite != media.DoctorSuiteQuick || options.Timeout != 17*time.Second {
				t.Fatalf("media options = %#v", options)
			}
			return media.DoctorReport{Status: "ok", LibRaw: media.LibRawProbe{CaptureMetadataContract: media.RawCaptureMetadataContract}}
		},
	}
	if err := qualifyCandidateMedia(context.Background(), plan, config); err != nil || !called {
		t.Fatalf("qualifyCandidateMedia() err=%v called=%v", err, called)
	}
}

func TestQualifyCandidateMediaFailsClosed(t *testing.T) {
	plan := releaseContractPlan(t)
	for _, test := range []struct {
		name   string
		ctx    context.Context
		config releaseMediaConfig
		want   error
	}{
		{name: "missing capture contract", ctx: context.Background(), config: releaseMediaConfig{timeout: time.Second, headerProbe: func(context.Context, string) bool { return true }, probe: func(context.Context, media.DoctorOptions) media.DoctorReport { return media.DoctorReport{Status: "ok"} }}, want: ErrUnavailable},
		{name: "unhealthy", ctx: context.Background(), config: releaseMediaConfig{timeout: time.Second, headerProbe: func(context.Context, string) bool { return true }, probe: func(context.Context, media.DoctorOptions) media.DoctorReport { return media.DoctorReport{} }}, want: ErrUnavailable},
		{name: "header unhealthy", ctx: context.Background(), config: releaseMediaConfig{timeout: time.Second, headerProbe: func(context.Context, string) bool { return false }, probe: func(context.Context, media.DoctorOptions) media.DoctorReport {
			t.Fatal("doctor ran after failed header")
			return media.DoctorReport{}
		}}, want: ErrUnavailable},
		{name: "missing probe", ctx: context.Background(), config: releaseMediaConfig{timeout: time.Second}, want: ErrUnavailable},
		{name: "missing header probe", ctx: context.Background(), config: releaseMediaConfig{timeout: time.Second, probe: func(context.Context, media.DoctorOptions) media.DoctorReport {
			return media.DoctorReport{Status: "ok", LibRaw: media.LibRawProbe{CaptureMetadataContract: media.RawCaptureMetadataContract}}
		}}, want: ErrUnavailable},
		{name: "invalid timeout", ctx: context.Background(), config: releaseMediaConfig{headerProbe: func(context.Context, string) bool { return true }, probe: func(context.Context, media.DoctorOptions) media.DoctorReport {
			return media.DoctorReport{Status: "ok", LibRaw: media.LibRawProbe{CaptureMetadataContract: media.RawCaptureMetadataContract}}
		}}, want: ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := qualifyCandidateMedia(test.ctx, plan, test.config); !errors.Is(err, test.want) {
				t.Fatalf("qualifyCandidateMedia() error=%v want=%v", err, test.want)
			}
		})
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	err := qualifyCandidateMedia(canceled, plan, releaseMediaConfig{timeout: time.Second, headerProbe: func(context.Context, string) bool { called = true; return true }, probe: func(context.Context, media.DoctorOptions) media.DoctorReport {
		called = true
		return media.DoctorReport{Status: "ok", LibRaw: media.LibRawProbe{CaptureMetadataContract: media.RawCaptureMetadataContract}}
	}})
	if !errors.Is(err, ErrUnavailable) || called {
		t.Fatalf("canceled qualification err=%v called=%v", err, called)
	}
}
