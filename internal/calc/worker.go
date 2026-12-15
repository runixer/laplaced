package calc

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"time"
)

// workerEnv marks a process started by Runner as a calculator worker.
const workerEnv = "LAPLACED_CALC_WORKER"

// maxRequestBytes bounds the worker's stdin: history plus code is at most
// MaxCalls programs of MaxCodeChars each.
const maxRequestBytes = 1 << 20

// hookInstalled records that this binary's main calls
// RunWorkerIfRequested. NewRunner refuses to start without it: re-executing
// a binary that ignores worker mode would start a second copy of the
// program instead of a calculator.
var hookInstalled bool

// RunWorkerIfRequested must be the first statement of main in every binary
// that runs the calculate tool. In a worker process it executes the
// request from stdin, writes the result to stdout and exits; otherwise it
// returns immediately.
func RunWorkerIfRequested() {
	if os.Getenv(workerEnv) != "1" {
		hookInstalled = true
		return
	}
	os.Exit(serveWorker(os.Stdin, os.Stdout))
}

func serveWorker(in io.Reader, out io.Writer) int {
	var req request
	if err := json.NewDecoder(io.LimitReader(in, maxRequestBytes)).Decode(&req); err != nil {
		return 2
	}
	// Watchdog: the parent kills the worker at the same deadline, but if
	// the parent died first nobody would; the worker ends itself.
	time.AfterFunc(workerDeadline(req.Limits.withDefaults(), len(req.History))+time.Second, func() { os.Exit(4) })
	res := engine{}.execute(context.Background(), req)
	if err := json.NewEncoder(out).Encode(res); err != nil {
		return 3
	}
	return 0
}
