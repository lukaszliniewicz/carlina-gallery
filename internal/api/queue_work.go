package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/queue"
)

// Work is what programs do for the queue. They see nothing but the photos that they
// get here.
type Work interface {
	Next(ctx context.Context, worker queue.Worker, wanted queue.Wanted) (queue.Batch, error)
	Claimed(ctx context.Context, worker queue.Worker, claim string) (entry, model string, err error)
	HandIn(ctx context.Context, worker queue.Worker, claim string, answers []queue.Answer) ([]queue.Outcome, error)
	Keep(ctx context.Context, worker queue.Worker, claim string, minutes int) (photos int, err error)
	GiveBack(ctx context.Context, worker queue.Worker, claim string, minutes int, numbers ...int) error
}

// maximumWorkPicture is far more than a large preview has.
const maximumWorkPicture = 16 << 20

// work is a batch with its pictures.
type work struct {
	queue.Batch
	Photos []workPhoto `json:"photos"`
}

type workPhoto struct {
	queue.Task
	// Picture is a JPEG, in JSON as Base64.
	Picture []byte `json:"picture"`
}

// handedIn is what has become of the answers about a batch, with the next one.
type handedIn struct {
	Results []queue.Outcome `json:"results"`
	Next    *work           `json:"next,omitempty"`
}

func registerQueueWorkRoutes(mux *routes, dependencies Dependencies) {
	mux.HandleFunc("POST /api/v1/queue/claims", changeQueue(dependencies,
		func(_ context.Context, request *http.Request, person describer, body struct {
			// Model is the name that its results get.
			Model string `json:"model"`
			// Entry is the only one that counts. Without it, all do in their order.
			Entry   string `json:"entry"`
			Photos  int    `json:"photos"`
			Minutes int    `json:"minutes"`
		}) (any, error) {
			return nextWork(request, dependencies, queue.Worker{Actor: person.actor, Model: body.Model},
				queue.Wanted{Entry: body.Entry, Photos: body.Photos, Minutes: body.Minutes})
		}))
	mux.HandleFunc("POST /api/v1/queue/claims/{claimID}/results", changeQueue(dependencies,
		func(ctx context.Context, request *http.Request, person describer, body struct {
			Results []queue.Answer `json:"results"`
			// Next asks for more photos in the same call, for the same model.
			Next *struct {
				Photos  int `json:"photos"`
				Minutes int `json:"minutes"`
				// SameEntry keeps to the entry of this claim.
				SameEntry bool `json:"same_entry"`
			} `json:"next"`
		}) (any, error) {
			var wanted queue.Wanted
			if body.Next != nil {
				wanted.Photos, wanted.Minutes = body.Next.Photos, body.Next.Minutes
				if err := wanted.Check(); err != nil {
					return nil, err
				}
			}
			worker, claim := queue.Worker{Actor: person.actor}, request.PathValue("claimID")
			// Before the results, because a photo that has failed forgets its claim.
			entry, model, err := dependencies.Queue.Claimed(ctx, worker, claim)
			if err != nil {
				return nil, err
			}
			var answer handedIn
			if answer.Results, err = dependencies.Queue.HandIn(ctx, worker, claim, body.Results); err != nil {
				return nil, err
			}
			if body.Next == nil || model == "" {
				return answer, nil
			}
			if body.Next.SameEntry {
				wanted.Entry = entry
			}
			worker.Model = model
			next, err := nextWork(request, dependencies, worker, wanted)
			if errors.Is(err, queue.ErrNotFound) { // somebody has paused or removed the entry
				next, err = work{Photos: []workPhoto{}}, nil
			}
			if err != nil {
				// The program has to hear in any case that its results are stored.
				dependencies.Logger.Error("no next photos for a program", "request_id", requestID(request), "error", err)
				return answer, nil
			}
			answer.Next = &next
			return answer, nil
		}))
	mux.HandleFunc("PATCH /api/v1/queue/claims/{claimID}", changeQueue(dependencies,
		func(ctx context.Context, request *http.Request, person describer, body struct {
			// Minutes is how long from now. With 0, the photos go back.
			Minutes *int `json:"minutes"`
		}) (any, error) {
			if body.Minutes == nil {
				return nil, photolist.InputError("say for how many minutes from now")
			}
			photos, err := dependencies.Queue.Keep(ctx, queue.Worker{Actor: person.actor}, request.PathValue("claimID"), *body.Minutes)
			return map[string]int{"photos": photos}, err
		}))
}

// nextWork claims photos and reads their pictures. Nobody gets a photo whose picture
// cannot be read at this moment. It goes back to the queue, where it waits a minute.
func nextWork(request *http.Request, dependencies Dependencies, worker queue.Worker, wanted queue.Wanted) (work, error) {
	ctx := request.Context()
	batch, err := dependencies.Queue.Next(ctx, worker, wanted)
	if err != nil {
		return work{}, err
	}
	found := work{Batch: batch, Photos: []workPhoto{}}
	var without []int
	for _, task := range batch.Photos {
		picture, err := workPicture(ctx, dependencies, worker.UserID, task, batch.Size)
		if err != nil {
			dependencies.Logger.Warn("a program does not get a photo without a picture", "request_id", requestID(request), "asset_id", task.Photo.ID, "error", err)
			without = append(without, task.Number)
			continue
		}
		found.Photos = append(found.Photos, workPhoto{task, picture})
	}
	if len(without) == 0 {
		return found, nil
	}
	// The photos go back even if the program has gone. If that fails, its time for them ends
	// by itself, and it can work on the others until then.
	back, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err = dependencies.Queue.GiveBack(back, worker, batch.Claim, 1, without...)
	if len(found.Photos) > 0 {
		if err != nil {
			dependencies.Logger.Error("give back the photos without a picture", "request_id", requestID(request), "error", err)
		}
		return found, nil
	}
	if err != nil {
		return work{}, err
	}
	later := dependencies.Now().Add(time.Minute)
	return work{Batch: queue.Batch{Later: &later}, Photos: []workPhoto{}}, nil
}

func workPicture(ctx context.Context, dependencies Dependencies, userID string, task queue.Task, size media.PreviewSize) ([]byte, error) {
	preview := task.Photo.Previews.Medium
	if size == media.PreviewLarge {
		preview = task.Photo.Previews.Large
	}
	delivery, err := dependencies.Gallery.OpenPreview(ctx, userID, preview.ID, false)
	if err != nil {
		return nil, err
	}
	defer delivery.Reader.Close() //nolint:errcheck
	return io.ReadAll(io.LimitReader(delivery.Reader, maximumWorkPicture))
}
