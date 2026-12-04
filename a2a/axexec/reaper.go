package axexec

import (
	"context"
	"slices"
	"time"

	axv1alpha1 "github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	defaultListPageSize = int32(500)
	defaultReapInterval = time.Minute
)

// ReapFilter selects managed AX tasks eligible for idle TTL deletion.
type ReapFilter struct {
	Atespace     string
	ManagedBy    string
	DefaultTask  string
	TTL          time.Duration
	AllowedModes []string
}

// RunReaper runs ReapExpiredTasks on interval until ctx is canceled.
func (c *Client) RunReaper(ctx context.Context, interval time.Duration, filter ReapFilter) {
	if interval <= 0 {
		interval = defaultReapInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.ReapExpiredTasks(ctx, filter)
		}
	}
}

// ReapExpiredTasks lists tasks in filter.Atespace and deletes managed tasks
// whose last activity is older than filter.TTL. It returns the count deleted.
func (c *Client) ReapExpiredTasks(ctx context.Context, filter ReapFilter) int {
	if filter.TTL <= 0 {
		return 0
	}
	atespace := filter.Atespace
	if atespace == "" {
		atespace = DefaultAtespace
	}
	modes := filter.AllowedModes
	if len(modes) == 0 {
		modes = []string{TaskModeSession, TaskModeEphemeral}
	}
	now := c.now()
	reaped := 0
	var pageToken string
	for {
		if ctx.Err() != nil {
			return reaped
		}
		resp, err := c.axClient.ListTasks(ctx, &axv1alpha1.ListTasksRequest{
			Atespace:  atespace,
			PageSize:  defaultListPageSize,
			PageToken: pageToken,
		})
		if err != nil {
			if ctx.Err() == nil && c.cfg.Logger != nil {
				c.cfg.Logger.Warn("failed to list AX tasks for TTL reap", "atespace", atespace, "err", err)
			}
			return reaped
		}
		for _, task := range resp.GetTasks() {
			if c.maybeReapTask(ctx, atespace, filter, modes, task, now) {
				reaped++
			}
		}
		pageToken = resp.GetNextPageToken()
		if pageToken == "" {
			return reaped
		}
	}
}

func (c *Client) maybeReapTask(ctx context.Context, atespace string, filter ReapFilter, modes []string, task *axv1alpha1.Task, now time.Time) bool {
	meta := task.GetMetadata()
	if meta == nil {
		return false
	}
	labels := meta.GetLabels()
	if filter.ManagedBy != "" && labels[LabelManagedBy] != filter.ManagedBy {
		return false
	}
	mode := labels[LabelTaskMode]
	if !slices.Contains(modes, mode) {
		return false
	}
	taskName := meta.GetName()
	if taskName == "" || (filter.DefaultTask != "" && taskName == filter.DefaultTask) {
		return false
	}
	baseTask := labels[LabelBaseTask]
	if baseTask == "" {
		baseTask = filter.DefaultTask
	}
	if !IsManagedTaskName(baseTask, mode, taskName) {
		return false
	}
	if mode == TaskModeSession {
		state := task.GetStatus().GetState()
		if state != axv1alpha1.TaskState_TASK_STATE_SUSPENDED &&
			state != axv1alpha1.TaskState_TASK_STATE_CRASHED &&
			state != axv1alpha1.TaskState_TASK_STATE_UNSPECIFIED {
			return false
		}
	}

	key := taskKey(atespace, taskName)
	c.lifecycleMu.Lock()
	if c.activeTurns[key] > 0 {
		c.lifecycleMu.Unlock()
		return false
	}
	localLast := c.lastActive[key]
	c.lifecycleMu.Unlock()

	lastSeen := TaskLastActivityTime(task, localLast)
	if lastSeen.IsZero() || now.Sub(lastSeen) <= filter.TTL {
		return false
	}

	taskLock := c.LockForTask(atespace, taskName)
	taskLock.Lock()
	defer taskLock.Unlock()

	c.lifecycleMu.Lock()
	if c.activeTurns[key] > 0 {
		c.lifecycleMu.Unlock()
		return false
	}
	localLast = c.lastActive[key]
	c.lifecycleMu.Unlock()

	lastSeen = TaskLastActivityTime(task, localLast)
	if lastSeen.IsZero() || now.Sub(lastSeen) <= filter.TTL {
		return false
	}

	delCtx, cancel := context.WithTimeout(ctx, c.cfg.DeleteTimeout)
	defer cancel()
	if _, err := c.axClient.DeleteTask(delCtx, &axv1alpha1.DeleteTaskRequest{
		Atespace: atespace,
		Name:     taskName,
	}); err != nil && status.Code(err) != codes.NotFound {
		if c.cfg.Logger != nil {
			c.cfg.Logger.Warn("failed to reap expired AX task", "atespace", atespace, "task", taskName, "err", err)
		}
		return false
	}

	c.lifecycleMu.Lock()
	if c.activeTurns[key] == 0 {
		delete(c.activeTurns, key)
		delete(c.lastActive, key)
		delete(c.lifecycleLocks, key)
	}
	c.lifecycleMu.Unlock()
	return true
}

// TaskLastActivityTime returns the most recent activity timestamp for task
// across local turn state, resource metadata, and AX status conditions.
func TaskLastActivityTime(task *axv1alpha1.Task, localLast time.Time) time.Time {
	meta := task.GetMetadata()
	best := maxTimestamp(localLast, protoTimestamp(meta.GetUpdateTime()), protoTimestamp(meta.GetCreateTime()))
	for _, cond := range task.GetStatus().GetConditions() {
		best = maxTimestamp(best, protoTimestamp(cond.GetUpdateTime()))
	}
	return best
}

func protoTimestamp(ts *timestamppb.Timestamp) time.Time {
	if ts == nil {
		return time.Time{}
	}
	return ts.AsTime()
}

func maxTimestamp(times ...time.Time) time.Time {
	var best time.Time
	for _, t := range times {
		if t.After(best) {
			best = t
		}
	}
	return best
}
