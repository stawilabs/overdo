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
	// Until is when the run a maintenance job belongs to gives way to that of the
	// next hour, in Unix seconds. Pass is the job's number in the run.
	Until int64 `json:"until,omitempty"`
	Pass  int   `json:"pass,omitempty"`
}

// maintenanceEvery is how often Trustage starts maintenance.
const maintenanceEvery = time.Hour

// headerDedupe names a message to JetStream, which drops one whose name it has
// seen in the last two minutes. Other brokers ignore it.
const headerDedupe = "Nats-Msg-Id"

// Jobs puts work on JobQueue.
type Jobs struct{ queue Publisher }

// NewJobs returns the jobs that queue carries.
func NewJobs(queue Publisher) *Jobs { return &Jobs{queue: queue} }

// QueueFire has one version of a check-in fired.
func (j *Jobs) QueueFire(ctx context.Context, checkinID string, version uint) error {
	return j.publish(ctx, Job{Kind: jobFire, CheckinID: checkinID, Version: version})
}

// QueueMaintenance starts a run of maintenance: a pass, and others after it while
// there is work left and the next run is not due. So there is one run at a time.
// Started twice in the same minute, it is the same run.
func (j *Jobs) QueueMaintenance(ctx context.Context) error {
	until := time.Now().Truncate(time.Minute).Add(maintenanceEvery)
	return j.queuePass(ctx, Job{Kind: jobMaintain, Until: until.Unix(), Pass: 1})
}

func (j *Jobs) queuePass(ctx context.Context, job Job) error {
	return j.publish(ctx, job, map[string]string{
		headerDedupe: fmt.Sprintf("%s-%d-%d", job.Kind, job.Until, job.Pass),
	})
}

func (j *Jobs) publish(ctx context.Context, job Job, headers ...map[string]string) error {
	err := retry(ctx, queueRetryFor, job.Kind, func() error {
		return j.queue.Publish(ctx, JobQueue, job, headers...)
	})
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
		countCheckin(ctx, kindUnknown, resultGivenUp)
		return fmt.Errorf("job: %w", queue.ErrDecode)
	}
	switch {
	case job.Kind == jobFire && job.CheckinID != "":
		return retry(ctx, appconfig.JobRetryFor, job.CheckinID, func() error { return w.fire(ctx, job) })
	case job.Kind == jobMaintain:
		return w.maintain(ctx, job)
	}
	countCheckin(ctx, kindUnknown, resultGivenUp)
	return fmt.Errorf("job of kind %q: %w", job.Kind, queue.ErrDecode)
}

// maintain makes one pass and, while there is more to do, has another follow. The
// next one goes behind the check-ins that are waiting, and there is one at a time.
// When the next run is due, the rest is left to that one, as is what fails:
// redelivered, it would be one more job each hour of an outage.
func (w *jobWorker) maintain(ctx context.Context, job Job) error {
	report, err := w.upkeep.Run(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		util.Log(ctx).WithError(err).Error("maintenance failed; the next one goes on")
	}
	if !report.More || time.Now().Unix() >= job.Until {
		return nil
	}
	job.Pass++
	return w.jobs.queuePass(ctx, job)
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
