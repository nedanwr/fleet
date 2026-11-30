package supervisor_test

import (
	"github.com/nedanwr/fleet/internal/supervisor"
	"github.com/nedanwr/fleet/internal/worker"
)

func init() { supervisor.SetTestWorker(worker.Run) }
