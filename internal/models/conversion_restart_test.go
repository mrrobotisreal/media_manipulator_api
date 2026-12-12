package models

import "testing"

// MM237: the refunded restart message and its code are recognised; the
// no-refund message never claims the code.
func TestRestartMessages(t *testing.T) {
	if !IsInterruptedByRestart(InterruptedByRestartMessage) || !IsInterruptedByRestart(" "+ErrorCodeInterruptedByRestart) {
		t.Fatal("the refunded restart message must be recognised")
	}
	if IsInterruptedByRestart(InterruptedNoRefundMessage) {
		t.Fatal("the no-refund message never claims the refunded code")
	}
	if IsInterruptedByRestart("ffmpeg exited 1") {
		t.Fatal("an ordinary failure is not a restart")
	}
}
