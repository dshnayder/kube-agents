package axexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	ateenvv1alpha "github.com/agent-substrate/env/proto/ateenv/v1alpha"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/gke-labs/kube-agents/a2a/axgrants"
)

const (
	stdinChunkBytes = 64 << 10
	// MaxStreamReconnectErrors is the maximum consecutive reconnect failures
	// tolerated before RunProcess aborts stream recovery.
	MaxStreamReconnectErrors = 5
)

// ProcessSpec describes one command to execute inside an AX actor.
type ProcessSpec struct {
	Command []string
	Cwd     string
	Env     map[string]string
	Stdin   []byte
}

// ProcessResult holds the collected output and exit code of a completed process.
type ProcessResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int32
}

// GrantOptions brackets a process run with an active axgrants.Grant in JetStream KV.
type GrantOptions struct {
	KV       jetstream.KeyValue
	Grant    axgrants.Grant
	Required bool
}

// RunProcess starts a process inside an AX actor over atenet-router, streams
// stdin and stdout/stderr with byte-offset reconnect, sends SIGNAL_TERM on
// context cancellation, and brackets the execution with an axgrants turn grant
// when grantOpts specifies a KV store and ActorUID.
// When grantOpts.Required is true, RunProcess refuses to start the process if
// the KV store is nil, ActorUID is empty, or Put returns an error.
func (c *Client) RunProcess(
	ctx context.Context,
	atespace, actor string,
	spec ProcessSpec,
	grantOpts *GrantOptions,
) (ProcessResult, error) {
	if grantOpts != nil {
		switch {
		case grantOpts.KV == nil:
			if grantOpts.Required {
				return ProcessResult{}, fmt.Errorf("publish AX actor grant for %s: jetstream key-value store is nil", grantOpts.Grant.TaskName)
			}
		case grantOpts.Grant.ActorUID == "":
			if grantOpts.Required {
				return ProcessResult{}, fmt.Errorf("publish AX actor grant for %s: actor_uid is empty", grantOpts.Grant.TaskName)
			}
		default:
			grant := grantOpts.Grant
			if grant.ExpiresAt.IsZero() {
				now := c.now()
				grant.ExpiresAt = now.Add(c.cfg.GrantTTL)
				if deadline, ok := ctx.Deadline(); ok && deadline.After(now) {
					grant.ExpiresAt = deadline
				}
			}
			if err := axgrants.Put(ctx, grantOpts.KV, grant); err != nil {
				return ProcessResult{}, fmt.Errorf("publish AX actor grant for %s: %w", grant.TaskName, err)
			}
			defer func() {
				delCtx, cancel := context.WithTimeout(context.Background(), c.cfg.GrantCleanupTimeout)
				defer cancel()
				if delErr := axgrants.Delete(delCtx, grantOpts.KV, grant.ActorUID); delErr != nil && c.cfg.Logger != nil {
					c.cfg.Logger.Warn("failed to delete AX actor grant",
						"actor_uid", grant.ActorUID,
						"task", grant.TaskName,
						"err", delErr)
				}
			}()
		}
	}

	targetHeader := atespace + "/" + actor
	outCtx := metadata.AppendToOutgoingContext(ctx, TargetActorHeader, targetHeader)

	useStdin := len(spec.Stdin) > 0
	proc, err := c.procClient.StartProcess(outCtx, &ateenvv1alpha.StartProcessRequest{
		Command: spec.Command,
		Cwd:     spec.Cwd,
		Env:     spec.Env,
		Stdin:   useStdin,
	})
	if err != nil {
		return ProcessResult{}, fmt.Errorf("start process in actor %s: %w", targetHeader, err)
	}
	processID := proc.GetProcessId()

	var exited atomic.Bool
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			if exited.Load() {
				return
			}
			sigBase := metadata.AppendToOutgoingContext(context.Background(), TargetActorHeader, targetHeader)
			sigCtx, cancel := context.WithTimeout(sigBase, c.cfg.SignalTimeout)
			defer cancel()
			_, _ = c.procClient.SignalProcess(sigCtx, &ateenvv1alpha.SignalProcessRequest{
				ProcessId: processID,
				Signal:    ateenvv1alpha.Signal_SIGNAL_TERM,
			})
		case <-done:
		}
	}()

	var stdinErrCh chan error
	if useStdin {
		stdinErrCh = make(chan error, 1)
		go func() {
			stdinErrCh <- c.writeProcessStdin(outCtx, processID, spec.Stdin)
		}()
	}

	var stdoutBuf bytes.Buffer
	var stderrBuf bytes.Buffer
	sawExit := false
	var exitCode int32
	consecutiveErrors := 0

streamLoop:
	for {
		stream, err := c.procClient.StreamProcessOutput(outCtx, &ateenvv1alpha.StreamProcessOutputRequest{
			ProcessId:    processID,
			StdoutOffset: int64(stdoutBuf.Len()),
			StderrOffset: int64(stderrBuf.Len()),
			Follow:       true,
		})
		if err != nil {
			if outCtx.Err() == nil && isReconnectableStreamError(err) &&
				c.shouldRetryStreamError(outCtx, processID, &consecutiveErrors, MaxStreamReconnectErrors) {
				if c.cfg.Logger != nil {
					c.cfg.Logger.Warn("reopen AX process output stream after open error",
						"actor", targetHeader,
						"process_id", processID,
						"stdout_offset", stdoutBuf.Len(),
						"stderr_offset", stderrBuf.Len(),
						"code", status.Code(err).String(),
						"err", err)
				}
				if waitErr := waitStreamRetry(outCtx, c.cfg.GetProcessPollInterval); waitErr != nil {
					return ProcessResult{}, waitErr
				}
				continue streamLoop
			}
			return ProcessResult{}, fmt.Errorf("stream process %s output in actor %s: %w", processID, targetHeader, err)
		}

		for {
			msg, recvErr := stream.Recv()
			if msg != nil {
				gotBytes := false
				if outBytes := msg.GetStdout(); len(outBytes) > 0 {
					_, _ = stdoutBuf.Write(outBytes)
					gotBytes = true
				}
				if errBytes := msg.GetStderr(); len(errBytes) > 0 {
					_, _ = stderrBuf.Write(errBytes)
					gotBytes = true
				}
				if gotBytes {
					consecutiveErrors = 0
				}
				if exitProc := msg.GetExit(); exitProc != nil {
					sawExit = true
					exitCode = exitProc.GetExitCode()
					exited.Store(true)
				}
			}
			if errors.Is(recvErr, io.EOF) {
				break streamLoop
			}
			if recvErr != nil {
				if sawExit {
					break streamLoop
				}
				if outCtx.Err() == nil && isReconnectableStreamError(recvErr) &&
					c.shouldRetryStreamError(outCtx, processID, &consecutiveErrors, MaxStreamReconnectErrors) {
					if c.cfg.Logger != nil {
						c.cfg.Logger.Warn("reopen AX process output stream after recv error",
							"actor", targetHeader,
							"process_id", processID,
							"stdout_offset", stdoutBuf.Len(),
							"stderr_offset", stderrBuf.Len(),
							"code", status.Code(recvErr).String(),
							"err", recvErr)
					}
					if waitErr := waitStreamRetry(outCtx, c.cfg.GetProcessPollInterval); waitErr != nil {
						return ProcessResult{}, waitErr
					}
					continue streamLoop
				}
				return ProcessResult{}, fmt.Errorf("read process %s output in actor %s: %w", processID, targetHeader, recvErr)
			}
		}
	}

	if stdinErrCh != nil {
		if writeErr := <-stdinErrCh; writeErr != nil && !sawExit && outCtx.Err() != nil {
			return ProcessResult{}, writeErr
		}
	}

	if !sawExit {
		code, pollErr := c.waitForProcessExit(outCtx, processID, targetHeader)
		if pollErr != nil {
			return ProcessResult{}, pollErr
		}
		exitCode = code
		exited.Store(true)
	}

	return ProcessResult{
		Stdout:   stdoutBuf.Bytes(),
		Stderr:   stderrBuf.Bytes(),
		ExitCode: exitCode,
	}, nil
}

func (c *Client) writeProcessStdin(ctx context.Context, processID string, data []byte) error {
	stream, err := c.procClient.WriteProcessInput(ctx)
	if err != nil {
		return fmt.Errorf("open WriteProcessInput stream for %s: %w", processID, err)
	}
	for offset := 0; offset < len(data); offset += stdinChunkBytes {
		end := min(offset+stdinChunkBytes, len(data))
		isLast := end == len(data)
		msg := &ateenvv1alpha.WriteProcessInputRequest{
			Data:  data[offset:end],
			Close: isLast,
		}
		if offset == 0 {
			msg.ProcessId = processID
		}
		if err := stream.Send(msg); err != nil {
			return err
		}
	}
	_, err = stream.CloseAndRecv()
	return err
}

// isReconnectableStreamError reports whether the caller can recover a
// StreamProcessOutput error from the last received byte offsets.
func isReconnectableStreamError(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Aborted,
		codes.Internal, codes.Unknown, codes.Canceled:
		return true
	default:
		return false
	}
}

// shouldRetryStreamError checks whether RunProcess should reopen
// StreamProcessOutput after a reconnectable error. It resets consecutiveErrors
// when GetProcess confirms that the process still runs, stops on NotFound, and
// caps consecutive failures otherwise.
func (c *Client) shouldRetryStreamError(ctx context.Context, processID string, consecutiveErrors *int, maxErrors int) bool {
	if ctx.Err() != nil {
		return false
	}
	proc, err := c.procClient.GetProcess(ctx, &ateenvv1alpha.GetProcessRequest{
		ProcessId: processID,
	})
	if ctx.Err() != nil {
		return false
	}
	if err == nil {
		if proc.GetState() == ateenvv1alpha.ProcessState_PROCESS_STATE_RUNNING {
			*consecutiveErrors = 0
			return true
		}
		*consecutiveErrors++
		return *consecutiveErrors <= maxErrors
	}
	if status.Code(err) == codes.NotFound {
		return false
	}
	*consecutiveErrors++
	return *consecutiveErrors <= maxErrors
}

func waitStreamRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) waitForProcessExit(ctx context.Context, processID, targetHeader string) (int32, error) {
	ticker := time.NewTicker(c.cfg.GetProcessPollInterval)
	defer ticker.Stop()
	for {
		proc, err := c.procClient.GetProcess(ctx, &ateenvv1alpha.GetProcessRequest{
			ProcessId: processID,
		})
		if err != nil {
			return 0, fmt.Errorf("poll process %s in actor %s: %w", processID, targetHeader, err)
		}
		if proc.GetState() == ateenvv1alpha.ProcessState_PROCESS_STATE_EXITED {
			return proc.GetExitCode(), nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ticker.C:
		}
	}
}
