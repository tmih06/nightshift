package runs

import (
	"testing"

	"github.com/tmih06/nightshift/internal/services/checkout"
)

// ompigWorker is how the ompig-slim pool hosts a resident worker.
func ompigWorker(t *testing.T) checkout.Worker {
	t.Helper()
	w, ok := checkout.WorkerForPool("ompig-slim-pool")
	if !ok {
		t.Fatal("the ompig-slim pool runs no resident worker")
	}
	return w
}
