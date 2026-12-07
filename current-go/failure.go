package current

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/broadcast"
	"go.laravel.com/queue"
)

type failureDetails struct {
	Type   string   `json:"type"`
	Frames []string `json:"frames,omitempty"`
	Status int      `json:"status,omitempty"`
}

var traceLocation = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,90}\.(?:go|s):[0-9]{1,9}$`)

func encodeFailure(err error, frames []string) string {
	value := failureDetails{Type: fmt.Sprintf("%T", err), Frames: frames}
	var rejected *broadcast.RejectedError
	if errors.As(err, &rejected) && rejected.Status >= 100 && rejected.Status <= 599 {
		value.Status = rejected.Status
	}
	if len(value.Frames) == 0 && value.Status == 0 {
		return clip(value.Type, 200)
	}
	if len(value.Type) > 200 {
		value.Type = clip(value.Type, 50)
	}
	raw, marshalErr := json.Marshal(value)
	if marshalErr != nil || len(raw) > 4096 {
		return clip(value.Type, 200)
	}
	return string(raw)
}

func panicFrames(err error) []string {
	var panicErr *queue.PanicError
	if !errors.As(err, &panicErr) {
		return nil
	}
	var frames []string
	for line := range strings.SplitSeq(string(panicErr.Stack[:min(len(panicErr.Stack), 32<<10)]), "\n") {
		if !strings.HasPrefix(line, "\t") {
			continue
		}
		location, _, _ := strings.Cut(strings.TrimSpace(line), " +")
		location = filepath.Base(location)
		if traceLocation.MatchString(location) {
			frames = append(frames, location)
			if len(frames) == 20 {
				break
			}
		}
	}
	return frames
}

// TraceError records safe stack locations for an error that an instrumented
// worker is about to return. It returns the same error to preserve semantics.
func TraceError(ctx context.Context, err error) error {
	capture, ok := ctx.Value(dashboardKey{}).(stepContext)
	if !ok || err == nil {
		return err
	}
	a := queue.AttemptOf(ctx)
	if a.ID() == "" {
		return err
	}
	pcs := make([]uintptr, 20)
	n := runtime.Callers(2, pcs)
	iter := runtime.CallersFrames(pcs[:n])
	var frames []string
	for {
		frame, more := iter.Next()
		location := filepath.Base(frame.File) + ":" + strconv.Itoa(frame.Line)
		if traceLocation.MatchString(location) {
			frames = append(frames, location)
		}
		if !more {
			break
		}
	}
	d := capture.dashboard
	d.submit(ctx, observation{Kind: "failure", Owner: d.owner, JobID: string(a.ID()), Attempt: a.Number(),
		At: time.Now().UnixMilli(), Failure: encodeFailure(err, frames)})
	return err
}
