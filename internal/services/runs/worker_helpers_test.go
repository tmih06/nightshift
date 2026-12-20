package runs

import (
	"testing"

	"github.com/tmih06/nightshift/internal/services/checkout"
)

// devinWorker is how the devin pool hosts a resident worker.
func devinWorker(t *testing.T) checkout.Worker {
	t.Helper()
	w, ok := checkout.WorkerForPool("devin-pool")
	if !ok {
		t.Fatal("the devin pool runs no resident worker")
	}
	return w
}
