package providers

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"sync"
	"time"
)

// plainPicture is a JPEG with one colour.
func plainPicture(shade color.RGBA) ([]byte, error) {
	canvas := image.NewRGBA(image.Rect(0, 0, 224, 224))
	draw.Draw(canvas, canvas.Bounds(), image.NewUniform(shade), image.Point{}, draw.Src)
	var picture bytes.Buffer
	return encodedJPEG(&picture, jpeg.Encode(&picture, canvas, nil))
}

// colourfulPicture is a JPEG with something in all of it. Every number has another one, so
// that no server can remember the answer.
func colourfulPicture(number, width, height int) ([]byte, error) {
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			canvas.SetRGBA(x, y, color.RGBA{
				R: uint8(x*255/width + number*37), G: uint8(y*255/height + number*11), B: uint8((x/16*y/16 + number*53) % 256), A: 255,
			})
		}
	}
	var picture bytes.Buffer
	return encodedJPEG(&picture, jpeg.Encode(&picture, canvas, pictureQuality))
}

// measureSpeed asks about one picture after the other, or some at once, for as long as
// given. Pictures without an answer do not count. Only without any answer there is no speed.
func measureSpeed(ctx context.Context, atOnce int, during time.Duration, ask func(ctx context.Context, number int) error) (Speed, error) {
	began := time.Now()
	if err := ask(ctx, 0); err != nil {
		return Speed{}, err
	}
	first := time.Since(began)
	began = time.Now()
	var mutex sync.Mutex
	asked, answered, failures, latest := 0, 0, 0, began
	var failure error
	var group sync.WaitGroup
	for range atOnce {
		group.Go(func() {
			for {
				mutex.Lock()
				if asked == speedPictures || failures >= speedFailures || asked >= atOnce && time.Since(began) >= during {
					mutex.Unlock()
					return
				}
				asked++
				number := asked
				mutex.Unlock()
				err := ask(ctx, number)
				mutex.Lock()
				if err == nil {
					answered, failures, latest = answered+1, 0, time.Now()
				} else {
					failures, failure = failures+1, err
				}
				mutex.Unlock()
			}
		})
	}
	group.Wait()
	if answered == 0 {
		return Speed{}, failure
	}
	took := max(latest.Sub(began), time.Millisecond)
	speed := Speed{PerSecond: float64(answered) / took.Seconds(), MeasuredAt: time.Now().UTC().Truncate(time.Second)}
	// One picture alone never takes longer than several that the model gets together.
	speed.LoadingSeconds = loadingTime(first.Seconds() - float64(atOnce)/speed.PerSecond)
	return speed, nil
}
