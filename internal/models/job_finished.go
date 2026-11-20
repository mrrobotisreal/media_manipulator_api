package models

// JobFinished is what the job manager hands the finished-job notifiers (MA23):
// a long, unwatched AI job, or (MA58) a long, unwatched push-only job. It carries ids and the tool id only, never a file name.
type JobFinished struct {
	UserID string
	JobID  string
	Tool   string // JobFacts.Tool, e.g. "ai_upscale"
	Failed bool
	// VisitorID / SessionID are the creating request's correlation ids, used for
	// the server_push_sent identity (empty = the emitter drops the event).
	VisitorID string
	SessionID string
	// PushOnly (MA58) marks a job from services.pushOnlyTools (a Darkroom
	// render): it is pushed to the owner's devices, and when no device accepts
	// it nothing else happens. The email notifier ignores it.
	PushOnly bool
}
