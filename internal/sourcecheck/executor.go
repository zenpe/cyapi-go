package sourcecheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

type Executor struct {
	Executable      string
	AllowUnconfined bool
}

func (e Executor) Preflight(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := prepareWorkerParent(e.AllowUnconfined); err != nil {
		return fmt.Errorf("%w: %v", ErrEnvironment, err)
	}
	return nil
}

type cappedWriter struct {
	bytes.Buffer
	limit    int
	exceeded bool
	cancel   context.CancelFunc
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	if len(p) > w.limit-w.Len() {
		w.exceeded = true
		w.cancel()
		return 0, ErrLimit
	}
	return w.Buffer.Write(p)
}

func (e Executor) Run(ctx context.Context, j Job) Result {
	start := time.Now()
	r := resultFor(j)
	fail := func(err error) Result {
		r.FailureOrigin = "probe"
		r.Reason = safe(err)
		r.ElapsedMS = time.Since(start).Milliseconds()
		if errors.Is(err, context.Canceled) {
			r.Outcome = OutcomeCanceled
		}
		finalizeResult(&r)
		return r
	}
	if err := j.validate(); err != nil {
		return fail(err)
	}
	payload, err := json.Marshal(j)
	if err != nil {
		return fail(err)
	}
	outBytes, err := e.execWorker(ctx, nil, payload, TaskTimeout, 256<<10)
	if err != nil {
		return fail(err)
	}
	var got Result
	if err = decodeLimited(bytes.NewReader(outBytes), &got, 256<<10); err != nil {
		return fail(fmt.Errorf("invalid worker response: %w", err))
	}
	if got.Format != ProtocolVersion || got.JobID != j.ID || got.ScriptSHA256 != j.ScriptSHA256 || got.SampleID != j.Sample.ID || got.Platform != j.Sample.Platform || got.Quality != j.Quality || got.ScriptPath != j.ScriptPath || got.ProbeVersion != ProbeVersion {
		return fail(errors.New("worker identity mismatch"))
	}
	return got
}

func (e Executor) RunBatch(ctx context.Context, b BatchJob) []Result {
	start := time.Now()
	failAll := func(err error) []Result {
		out := make([]Result, len(b.Samples))
		for i := range b.Samples {
			r := resultFor(b.item(i))
			r.FailureOrigin = "probe"
			r.Reason = safe(err)
			r.ElapsedMS = time.Since(start).Milliseconds()
			if errors.Is(err, context.Canceled) {
				r.Outcome = OutcomeCanceled
			}
			finalizeResult(&r)
			out[i] = r
		}
		return out
	}
	if err := b.validate(); err != nil {
		return failAll(err)
	}
	payload, err := json.Marshal(b)
	if err != nil {
		return failAll(err)
	}
	budget := 10*time.Second + time.Duration(len(b.Samples))*TaskTimeout
	outLimit := min(len(b.Samples)*(256<<10), 4<<20)
	outBytes, err := e.execWorker(ctx, []string{"--batch"}, payload, budget, outLimit)
	lines := bytes.Split(bytes.TrimSpace(outBytes), []byte("\n"))
	results := make([]Result, len(b.Samples))
	parsed := 0
	for i, line := range lines {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || i >= len(b.Samples) {
			break
		}
		var got Result
		if decErr := decodeLimited(bytes.NewReader(line), &got, 256<<10); decErr != nil {
			break
		}
		item := b.item(i)
		if got.Format != ProtocolVersion || got.JobID != item.ID || got.ScriptSHA256 != item.ScriptSHA256 || got.SampleID != item.Sample.ID || got.Platform != item.Sample.Platform || got.Quality != item.Quality || got.ScriptPath != item.ScriptPath || got.ProbeVersion != ProbeVersion {
			break
		}
		results[i] = got
		parsed++
	}
	if err != nil {
		if parsed == 0 {
			return failAll(err)
		}
		for i := parsed; i < len(b.Samples); i++ {
			r := resultFor(b.item(i))
			r.FailureOrigin = "probe"
			r.Reason = safe(err)
			r.ElapsedMS = time.Since(start).Milliseconds()
			if errors.Is(err, context.Canceled) {
				r.Outcome = OutcomeCanceled
			}
			finalizeResult(&r)
			results[i] = r
		}
		return results
	}
	if parsed != len(b.Samples) {
		if parsed == 0 {
			return failAll(errors.New("worker batch count mismatch"))
		}
		for i := parsed; i < len(b.Samples); i++ {
			r := resultFor(b.item(i))
			r.FailureOrigin = "probe"
			r.Reason = "worker batch count mismatch"
			r.ElapsedMS = time.Since(start).Milliseconds()
			finalizeResult(&r)
			results[i] = r
		}
	}
	return results
}

func (e Executor) execWorker(ctx context.Context, extraArgs []string, stdin []byte, timeout time.Duration, outLimit int) ([]byte, error) {
	if err := e.Preflight(ctx); err != nil {
		return nil, err
	}
	path := e.Executable
	if path == "" {
		var err error
		path, err = os.Executable()
		if err != nil {
			return nil, err
		}
	}
	work, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	args := append([]string{"_source-probe-worker"}, extraArgs...)
	if e.AllowUnconfined {
		args = append(args, "--allow-unconfined-worker")
	}
	cmd := exec.CommandContext(work, path, args...)
	cmd.WaitDelay = 2 * time.Second
	// No service tokens, provider cookies or configured proxy enter the worker.
	for _, key := range []string{"SystemRoot", "WINDIR", "TMP", "TEMP", "TMPDIR"} {
		if v, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+v)
		}
	}
	cmd.Env = append(cmd.Env, "GOMEMLIMIT=384MiB", "GOMAXPROCS=1")
	dir, err := os.MkdirTemp("", "cyapi-probe-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(stdin)
	out := &cappedWriter{limit: outLimit, cancel: cancel}
	stderr := &cappedWriter{limit: 256 << 10, cancel: cancel}
	cmd.Stdout = out
	cmd.Stderr = stderr
	err = cmd.Run()
	if cmd.Process != nil {
		cleanupWorker(cmd.Process.Pid)
	}
	if out.exceeded || stderr.exceeded {
		return out.Bytes(), errors.New("probe_limit: worker output")
	}
	if work.Err() != nil {
		return out.Bytes(), fmt.Errorf("worker terminated: %w", work.Err())
	}
	if err != nil {
		return out.Bytes(), fmt.Errorf("worker failed: %v %s", err, safe(stderr.String()))
	}
	return out.Bytes(), nil
}

// Keep protocol errors small and free of untrusted stack/output floods.
func WorkerError(w io.Writer, err error) { _, _ = io.WriteString(w, strings.TrimSpace(safe(err))+"\n") }
