package mailnotify

import "time"

// SetSettle lets a test see mail the moment it is indexed.
func SetSettle(j *Job, d time.Duration) { j.settle = d }
