package executor

import (
	"context"
	"log/slog"
	"os"
	"testing"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
)

// TestMain has client-go log the errors that it handles, and not pause after
// one. The pause is counted from the time of the error before, which starts
// as the wall clock when the process does. The clock of a synctest bubble
// starts in 2000, behind that. So an informer that reports an error in a
// bubble sleeps the years between (kubernetes/kubernetes#54236). A bubble's
// clock stops once its test returns, so that informer never ends, and the
// test fails as a deadlock.
func TestMain(m *testing.M) {
	utilruntime.ErrorHandlers = []utilruntime.ErrorHandler{
		func(ctx context.Context, err error, msg string, keysAndValues ...any) {
			slog.ErrorContext(ctx, msg, append([]any{"error", err}, keysAndValues...)...)
		},
	}
	os.Exit(m.Run())
}
