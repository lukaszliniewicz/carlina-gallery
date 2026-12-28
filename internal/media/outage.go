package media

import (
	"errors"
	"os/exec"
	"regexp"
	"syscall"
)

// CodeToolResources is the failure of a tool that was killed or had too little memory.
const CodeToolResources = "media.tool_resources"

// IsOutage says that a failure has nothing to do with the photo, so that it can be
// read later. While an original is copied, a full disk looks the same as a source
// that ends early, and both count.
func IsOutage(code string) bool {
	switch code {
	case "media.temporary_storage", "media.tool_unavailable", "media.source_read", CodeToolResources:
		return true
	}
	return false
}

// What the image libraries and the system say. The message itself is never kept.
// The two are apart, because a photo can be too much for the memory of this computer,
// while a full disk stops every photo and only until somebody makes room.
var diskFull = regexp.MustCompile(`(?i)no space left|disk quota exceeded`)
var resourceMessage = regexp.MustCompile(`(?i)out of memory|cannot allocate|unable to allocate|memory allocation|resource temporarily unavailable`)

// ownLimit is what libheif and libtiff say about their own limits for a photo. They call
// that a problem with memory too, but it is the same on every computer.
var ownLimit = regexp.MustCompile(`(?i)security limit|limit defined in open options`)

// outOfResources tells a tool that the system has stopped from one that gives up
// on a photo. A crash is not among them: a damaged photo can cause it every time.
func outOfResources(err error, output []byte) bool {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return status.Signal() == syscall.SIGKILL
		}
	}
	return resourceMessage.Match(output) && !ownLimit.Match(output)
}
