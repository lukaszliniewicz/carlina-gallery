package media

import (
	"errors"
	"os/exec"
	"runtime"
	"testing"
)

func TestAnExhaustedMachineIsNotABrokenPhoto(t *testing.T) {
	t.Parallel()
	failed := errors.New("exit status 1")
	for message, want := range map[string]bool{
		"vips_tracked: out of memory --- size == 412MB":                    true,
		"unable to write to file\nsystem error: No space left on device":   true,
		"fork: Resource temporarily unavailable":                           true,
		"VipsJpeg: premature end of JPEG image":                            false,
		"heif: Memory allocation error: Security limit exceeded: 40000 MB": false,
		"": false,
	} {
		code, _, retryable := ClassifyInspectionError(classifyCommandFailure(t.Context(), failed, []byte(message), "media.decode_failed", "broken", false))
		if IsOutage(code) != want || retryable != want {
			t.Errorf("%q is %s, retryable %t", message, code, retryable)
		}
		if code, _, _ := ClassifyRenderError(classifyRenderCommandFailure(t.Context(), failed, []byte(message))); IsOutage(code) != want {
			t.Errorf("%q is %s for a preview", message, code)
		}
	}
	if runtime.GOOS == "windows" {
		t.Skip("there are no signals")
	}
	for signal, want := range map[string]bool{"KILL": true, "SEGV": false} {
		err := exec.CommandContext(t.Context(), "sh", "-c", "kill -"+signal+" $$").Run()
		if err == nil || outOfResources(err, nil) != want {
			t.Errorf("a tool that ended with %s: %v", signal, err)
		}
	}
}
