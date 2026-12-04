package clubemail

import (
	"context"
	"time"
)

// Alarm runs the stuck alarm now (Run runs it after every pass).
func (w *Worker) Alarm(ctx context.Context) { w.alarm(ctx) }

// WithSleep makes the job wait with sleep (the tests do not wait).
func (j *Job) WithSleep(sleep func(context.Context, time.Duration) error) *Job {
	j.sleep = sleep
	return j
}
