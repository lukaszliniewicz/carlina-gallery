package workers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/queue"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const (
	// describingPause is how long nobody looks for new work if nothing happens.
	describingPause = 5 * time.Second
	// describingFailuresInARow make the gallery rest from a model that answers, but
	// never in a way that anybody can use. It costs time, and often money.
	describingFailuresInARow = 3
	maximumDescribedBytes    = 16 << 20
	// describingAnswerTokens leave room for a long text in a picture.
	describingAnswerTokens = 8192
)

// ConnectedProviders are the AI services as they are at this moment.
type ConnectedProviders interface {
	Registry(context.Context) (*providers.Registry, error)
}

// LostPictures makes a preview again whose file is gone.
type LostPictures interface {
	MissingFile(ctx context.Context, previewID string) error
}

// DescribingWorker asks the providers of the gallery about the photos in the queue that
// people have given to them. The queue remembers everything, so the worker can stop at any
// time and nothing is lost.
type DescribingWorker struct {
	queue     *queue.Service
	providers ConnectedProviders
	lost      LostPictures
	stores    map[string]storage.ObjectStore
	converter *media.Converter
	logger    *slog.Logger
	// breath is how long a place stays empty after the gallery itself was in trouble. If
	// the folder of the previews is gone, for example, others need not hurry.
	breath time.Duration

	// What follows belongs to the goroutine of Run.
	busy     map[queue.Writer]int       // photos with a model now
	failures map[queue.Writer]int       // in a row
	served   map[servedPerson]time.Time // when somebody had their last turn
	ended    chan described
}

type servedPerson struct {
	userID string
	writer queue.Writer
}

func NewDescribing(
	work *queue.Service, connected ConnectedProviders, lost LostPictures, store storage.ObjectStore, converter *media.Converter, logger *slog.Logger,
) *DescribingWorker {
	return &DescribingWorker{
		queue: work, providers: connected, lost: lost, stores: map[string]storage.ObjectStore{store.BackendKey(): store}, converter: converter, logger: logger,
		breath: time.Minute,
		busy:   map[queue.Writer]int{}, failures: map[queue.Writer]int{}, served: map[servedPerson]time.Time{}, ended: make(chan described),
	}
}

// Run describes photos until the context ends. Then it gives back those that are with a
// model.
func (worker *DescribingWorker) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := worker.begin(ctx); err != nil && ctx.Err() == nil {
			worker.logger.Error("give photos of the queue to AI services", "error", err)
		}
		select {
		case <-ctx.Done():
		case end := <-worker.ended:
			worker.settle(ctx, end)
		case <-time.After(describingPause):
		}
	}
	for _, photos := range worker.busy {
		for range photos {
			<-worker.ended
		}
	}
}

// begin gives photos to all models that can take some. People take turns, so nobody has
// to wait for the long entry of somebody else.
func (worker *DescribingWorker) begin(ctx context.Context) error {
	jobs, err := worker.queue.Jobs(ctx)
	if err != nil || len(jobs) == 0 {
		return err
	}
	registry, err := worker.providers.Registry(ctx)
	if err != nil {
		return err
	}
	known := registry.VisionProviders()
	person := func(job queue.Job) servedPerson { return servedPerson{job.UserID, job.Writer} }
	slices.SortStableFunc(jobs, func(a, b queue.Job) int { return worker.served[person(a)].Compare(worker.served[person(b)]) })
	for len(jobs) > 0 {
		job := jobs[0]
		jobs = jobs[1:]
		index := slices.IndexFunc(known, func(provider providers.VisionProvider) bool {
			return provider.Key == job.Writer.Provider && slices.Contains(provider.Models, job.Writer.Model)
		})
		if index < 0 {
			if err := worker.queue.Rest(ctx, job.Writer, queue.ProblemRefused); err != nil {
				return err
			}
			continue
		}
		atOnce := known[index].AtOnce
		if job.Trying {
			atOnce = 1
		}
		if worker.busy[job.Writer] >= atOnce {
			continue
		}
		one := describing{
			worker: worker, registry: registry, provider: known[index], trying: job.Trying,
			who: queue.Worker{Actor: queue.Actor{UserID: job.UserID}, Provider: job.Writer.Provider, Model: job.Writer.Model},
		}
		if one.batch, err = worker.queue.Next(ctx, one.who, queue.Wanted{Photos: 1, Minutes: one.minutes(1)}); err != nil {
			return err
		}
		if len(one.batch.Photos) == 0 {
			continue
		}
		worker.busy[job.Writer]++
		worker.served[person(job)] = time.Now()
		jobs = append(jobs, job)
		go func() { worker.ended <- one.run(ctx) }()
	}
	return nil
}

// described is how it went with a photo.
type described struct {
	writer queue.Writer
	// registry has the provider as it was asked.
	registry *providers.Registry
	trying   bool
	// works means that the model has given an answer that can be used.
	works bool
	// problem is one of the queue, or empty if this photo says nothing about the model.
	problem string
	// photo means that the provider is well and has a problem with this photo only.
	photo bool
	err   error // of the provider
}

// settle draws the conclusions for the next photos.
func (worker *DescribingWorker) settle(ctx context.Context, end described) {
	worker.busy[end.writer]--
	var err error
	switch {
	case end.works:
		worker.failures[end.writer] = 0
		if end.trying {
			err = worker.queue.Works(ctx, end.writer)
		}
	case end.problem != "":
		if now, err := worker.providers.Registry(ctx); err == nil && now != end.registry {
			// Somebody has changed the providers in the meantime, perhaps because of this
			// problem. The next photo shows whether it is still there.
			return
		}
		worker.failures[end.writer]++
		if end.photo && !end.trying && worker.failures[end.writer] < describingFailuresInARow {
			return
		}
		var refused *providers.ProviderError
		status := 0
		if errors.As(end.err, &refused) {
			status = refused.HTTPStatus
		}
		worker.logger.Warn("an AI service does not describe photos, the gallery tries again later", "provider", end.writer.Provider,
			"model", end.writer.Model, "problem", end.problem, "code", providers.ErrorCode(end.err), "http_status", status)
		err = worker.queue.Rest(ctx, end.writer, end.problem)
	}
	if err != nil && ctx.Err() == nil {
		worker.logger.Error("note how an AI service gets on", "error", err)
	}
}

var (
	errUnusable    = &providers.ProviderError{Code: "vision.response_invalid", Err: providers.ErrProviderResponse}
	errMissingFile = errors.New("the file of a preview is gone, a new one is made")
)

// describing is the work on one photo.
type describing struct {
	worker   *DescribingWorker
	registry *providers.Registry
	provider providers.VisionProvider
	who      queue.Worker
	batch    queue.Batch
	trying   bool
}

// minutes is enough time for some answers of the provider and for what the gallery does
// with them.
func (one describing) minutes(answers int) int {
	return min(answers*int(one.provider.Timeout/time.Minute)+5, 120)
}

func (one describing) run(ctx context.Context) described {
	end := described{writer: queue.Writer{Provider: one.who.Provider, Model: one.who.Model}, registry: one.registry, trying: one.trying}
	outcome, err := one.ask(ctx)
	var refused *providers.ProviderError
	switch {
	case err == nil:
		// If the photo has another file by now, nobody has looked at what the model says.
		end.works = outcome != queue.Again
	case ctx.Err() != nil:
		one.giveBack(ctx, 0)
	case errors.Is(err, queue.ErrWithdrawn):
		one.giveBack(ctx, 1)
	case !errors.As(err, &refused):
		one.worker.logger.Error("describe a photo", "error", err)
		one.giveBack(ctx, 1)
		select {
		case <-ctx.Done():
		case <-time.After(one.worker.breath):
		}
	default:
		end.problem, end.err = problemOf(refused), err
		if saysNothingAboutThePhoto(refused) {
			one.giveBack(ctx, 0)
			break
		}
		// The provider or the photo? Two plain pictures show it. The photo stays with this
		// worker until then.
		if _, err := one.worker.queue.Keep(ctx, one.who, one.batch.Claim, one.minutes(2)); err != nil {
			one.worker.logger.Error("keep a photo during the check of an AI service", "error", err)
		}
		if check := one.registry.CheckVision(ctx, one.provider.Key, one.provider.ConfigDigest, one.who.Model); check != nil {
			end.err = check
			if errors.As(check, &refused) {
				end.problem = problemOf(refused)
			}
			one.giveBack(ctx, 0)
			break
		}
		end.photo = true
		if _, err := one.handIn(ctx, queue.Answer{Failed: reasonOf(refused)}); err != nil {
			one.worker.logger.Error("note that a model has failed", "error", err)
		}
	}
	if ctx.Err() != nil {
		end.problem = ""
	}
	return end
}

// ask gets an answer for the photo and hands it in.
func (one describing) ask(ctx context.Context) (outcome string, err error) {
	picture, err := one.worker.queue.Picture(ctx, one.who, one.provider.ConfigDigest, one.batch.Claim)
	if err != nil {
		return "", err
	}
	data, err := readPicture(ctx, one.worker.stores, one.worker.converter, picture, maximumDescribedBytes)
	if errors.Is(err, storage.ErrObjectNotFound) {
		err = cmp.Or(one.worker.lost.MissingFile(ctx, picture.ID), errMissingFile)
	}
	if err != nil {
		return "", err
	}
	defer clear(data)
	words, form := one.batch.Question(one.batch.Photos[0])
	response, err := one.registry.GenerateVision(ctx, one.provider.Key, one.provider.ConfigDigest, providers.VisionRequest{
		ModelID: one.who.Model, Instructions: words, ResponseSchema: form, MediaType: "image/jpeg", Image: data, MaxOutputTokens: describingAnswerTokens,
		AuthorizeEgress: func(ctx context.Context) error {
			_, err := one.worker.queue.Picture(ctx, one.who, one.provider.ConfigDigest, one.batch.Claim)
			return err
		},
	})
	if err != nil {
		return "", err
	}
	var answer queue.Answer
	if json.Unmarshal(response.Components, &answer) != nil || one.batch.Unanswered(answer) {
		return "", errUnusable
	}
	if outcome, err = one.handIn(ctx, answer); err == nil && outcome == queue.Refused {
		err = errUnusable
	}
	return outcome, err
}

// saving is for what has to be written down also when the gallery stops: an answer that
// somebody has paid for, or that the photo waits again.
func saving(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
}

func (one describing) giveBack(ctx context.Context, minutes int) {
	ctx, cancel := saving(ctx)
	defer cancel()
	if err := one.worker.queue.GiveBack(ctx, one.who, one.batch.Claim, minutes); err != nil {
		one.worker.logger.Error("give back a photo", "error", err)
	}
}

func (one describing) handIn(ctx context.Context, answer queue.Answer) (string, error) {
	ctx, cancel := saving(ctx)
	defer cancel()
	answer.Number = one.batch.Photos[0].Number
	outcomes, err := one.worker.queue.HandIn(ctx, one.who, one.batch.Claim, []queue.Answer{answer})
	if err != nil {
		return "", err
	}
	return outcomes[0].State, nil
}

func problemOf(refused *providers.ProviderError) string {
	switch refused.Code {
	case "provider.rate_limited":
		return queue.ProblemLimit
	case "provider.timeout", "provider.unavailable", "provider.remote_error", "provider.response_invalid":
		return queue.ProblemNoAnswer
	}
	if refused.HTTPStatus == http.StatusPaymentRequired {
		return queue.ProblemLimit
	}
	return queue.ProblemRefused
}

// saysNothingAboutThePhoto is true for refusals that every photo would get.
func saysNothingAboutThePhoto(refused *providers.ProviderError) bool {
	switch refused.Code {
	case "provider.rate_limited", "provider.authentication", "provider.certificate", "provider.insecure_address", "provider.redirect_refused":
		return true
	}
	return refused.HTTPStatus == http.StatusPaymentRequired || refused.HTTPStatus == http.StatusNotFound
}

// reasonOf is what the page says about the photo.
func reasonOf(refused *providers.ProviderError) string {
	switch refused.Code {
	case "provider.request_rejected", "vision.blocked", "vision.request_invalid":
		return queue.Rejected
	case "vision.response_invalid", "vision.output_truncated", "provider.response_oversized":
		return queue.Unusable
	}
	return queue.NoAnswer
}
