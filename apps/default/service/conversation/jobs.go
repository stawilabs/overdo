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

// The kinds of jobs.
const (
	jobFire     = "fire"     // fire a check-in
	jobMaintain = "maintain" // make a maintenance pass
)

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

// QueueMaintenance has a maintenance pass made.
func (j *Jobs) QueueMaintenance(ctx context.Context) error {
	return j.publish(ctx, Job{Kind: jobMaintain})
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

// MaintenanceRunner makes one bounded maintenance pass.
type MaintenanceRunner interface {
	Run(ctx context.Context) (Report, error)
}

type jobWorker struct {
	firer  CheckinFirer
	upkeep MaintenanceRunner
	jobs   *Jobs
}

// NewJobWorker returns the worker that does what is on JobQueue. It puts what is
// left of maintenance back on it through jobs.
func NewJobWorker(firer CheckinFirer, upkeep MaintenanceRunner, jobs *Jobs) queue.SubscribeWorker {
	return &jobWorker{firer: firer, upkeep: upkeep, jobs: jobs}
}

// Handle implements queue.SubscribeWorker.
func (w *jobWorker) Handle(ctx context.Context, _ map[string]string, body []byte) error {
	var job Job
	if err := json.Unmarshal(body, &job); err != nil {
		return fmt.Errorf("job: %w", queue.ErrDecode)
	}
	switch {
	case job.Kind == jobFire && job.CheckinID != "":
		return retry(ctx, appconfig.JobRetryFor, job.CheckinID, func() error { return w.fire(ctx, job) })
	case job.Kind == jobMaintain:
		return w.maintain(ctx)
	}
	return fmt.Errorf("job of kind %q: %w", job.Kind, queue.ErrDecode)
}

// maintain makes one pass and, while there is more to do, has another follow. The
// next one goes behind the check-ins that are waiting, and there is one at a time.
// What fails is left to the next hour, not redelivered: it would be one more job
// each hour of an outage.
func (w *jobWorker) maintain(ctx context.Context) error {
	report, err := w.upkeep.Run(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		util.Log(ctx).WithError(err).Error("maintenance failed; the next one goes on")
	}
	if !report.More {
		return nil
	}
	return w.jobs.QueueMaintenance(ctx)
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
