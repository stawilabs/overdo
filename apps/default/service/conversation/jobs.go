package conversation

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/pitabwire/frame/v3"
	"github.com/pitabwire/frame/v3/queue"
	"github.com/pitabwire/util"

	appconfig "stawi.org/overdo/apps/default/config"
)

// JobQueue is the reference of the queue Overdo puts its own work on. What
// calls Overdo to start a job only has to reach it once: the queue keeps the
// job until it is done.
const JobQueue = "overdo.jobs"

// jobFire is the kind of job that fires a check-in.
const jobFire = "fire"

// queueRetryFor is how long a request tries to queue a job. Trustage may make
// the request three times, and waits 30 seconds in all.
const queueRetryFor = 3 * time.Second

// Job is the message on JobQueue.
type Job struct {
	Kind string `json:"kind"`
	// CheckinID and Version are the check-in to fire.
	CheckinID string `json:"checkin_id,omitempty"`
	Version   uint   `json:"version,omitempty"`
}

// Jobs puts work on JobQueue.
type Jobs struct{ queue Publisher }

// NewJobs returns the jobs that queue carries.
func NewJobs(queue Publisher) *Jobs { return &Jobs{queue: queue} }

// QueueFire has one version of a check-in fired.
func (j *Jobs) QueueFire(ctx context.Context, checkinID string, version uint) error {
	return j.publish(ctx, Job{Kind: jobFire, CheckinID: checkinID, Version: version})
}

func (j *Jobs) publish(ctx context.Context, job Job) error {
	err := retry(ctx, queueRetryFor, job.Kind, func() error { return j.queue.Publish(ctx, JobQueue, job) })
	if err != nil {
		return fmt.Errorf("queue %s job: %w", job.Kind, err)
	}
	return nil
}

// CheckinFirer handles the timer of one version of a check-in.
type CheckinFirer interface {
	Fire(ctx context.Context, checkinID string, version uint) (string, error)
}

type jobWorker struct{ firer CheckinFirer }

// NewJobWorker returns the worker that does what is on JobQueue.
func NewJobWorker(firer CheckinFirer) queue.SubscribeWorker {
	return &jobWorker{firer: firer}
}

// Handle implements queue.SubscribeWorker.
func (w *jobWorker) Handle(ctx context.Context, _ map[string]string, body []byte) error {
	var job Job
	if err := json.Unmarshal(body, &job); err != nil {
		return fmt.Errorf("job: %w", queue.ErrDecode)
	}
	if job.Kind != jobFire || job.CheckinID == "" {
		return fmt.Errorf("job of kind %q: %w", job.Kind, queue.ErrDecode)
	}
	return retry(ctx, appconfig.JobRetryFor, job.CheckinID, func() error { return w.fire(ctx, job) })
}

func (w *jobWorker) fire(ctx context.Context, job Job) error {
	result, err := w.firer.Fire(ctx, job.CheckinID, job.Version)
	if err != nil {
		return err
	}
	util.Log(ctx).Info("check-in fired", "checkin_id", job.CheckinID, "version", job.Version, "result", result)
	return nil
}

// JobQueueOptions register the job queue at uri, which Jobs publishes to, and
// worker on it.
func JobQueueOptions(uri string, worker queue.SubscribeWorker) []frame.Option {
	return ownQueueOptions(JobQueue, uri, worker)
}
