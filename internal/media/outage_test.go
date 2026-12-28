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
		"fork: Resource temporarily unavailable":                           true,
		"VipsJpeg: premature end of JPEG image":                            false,
		"heif: Memory allocation error: Security limit exceeded: 40000 MB": false,
		"tiff2vips: Cumulated memory allocation of 11536090 + 104857600 bytes is beyond the 52428800 cumulated byte limit defined in open options": false,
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
	// Memory can be too little for one photo, so that the pauses grow. A disk is full for
	// all of them, until somebody makes room.
	full := []byte("unable to write to file\nsystem error: No space left on device")
	for _, err := range []error{classifyCommandFailure(t.Context(), failed, full, "media.decode_failed", "broken", false), classifyRenderCommandFailure(t.Context(), failed, full)} {
		code, _, retryable := ClassifyRenderError(err)
		if code != "media.temporary_storage" || !IsOutage(code) || !retryable {
			t.Errorf("a full disk is %s, retryable %t", code, retryable)
		}
	}
	if runtime.GOOS == "windows" {
		t.Skip("there are no signals")
	}
	for signal, want := range map[string]bool{"KILL": true, "SEGV": false} {
		err := exec.CommandContext(t.Context(), "sh", "-c", "kill -"+signal+" $$").Run()
		// What it has said before a crash does not matter.
		if err == nil || outOfResources(err, nil) != want || outOfResources(err, []byte("out of memory")) != want {
			t.Errorf("a tool that ended with %s: %v", signal, err)
		}
	}
}
