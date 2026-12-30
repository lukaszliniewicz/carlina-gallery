package media

import (
	"context"
	"fmt"
	"image"
	"path/filepath"
	"strconv"
)

// CameraPictureProgram is the name of scripts/libraw-capabilities.cpp in the image.
const CameraPictureProgram = "carlina-libraw-capabilities"

// photoFile is the file that a photo is read from, in the private folder of a job. raw
// says that its picture has to be developed first.
type photoFile struct {
	path string
	raw  bool
}

func (photo photoFile) spec() string { return sourceLoadSpec(photo.path, photo.raw) }

// cameraPicture takes the JPEG out of a RAW file that the camera has put there, if it
// shows the whole photo with all its pixels. The colours and the light are then those
// that people know from the camera, and it is read much faster than the RAW file is
// developed. size is that of the upright picture. path is empty if there is
// no such JPEG, or if this file cannot be read, which developing it then says better.
func cameraPicture(
	ctx context.Context, runner commandRunner, command string, maximumBytes int64, original string,
) (path string, size image.Point, output []byte, err error) {
	path = filepath.Join(filepath.Dir(original), "camera.jpg")
	output, err = runner.Run(ctx, command, "--camera-picture", strconv.FormatInt(maximumBytes, 10), original, path)
	if err != nil {
		if ctx.Err() != nil || notStarted(err, output) || diskFull.Match(output) || outOfResources(err, output) {
			return "", size, output, err
		}
		return "", size, nil, nil
	}
	if _, err := fmt.Sscanf(string(output), "%d %d\n", &size.X, &size.Y); err != nil {
		return "", size, nil, nil // The program prints nothing if there is none.
	}
	return path, size, nil, nil
}
