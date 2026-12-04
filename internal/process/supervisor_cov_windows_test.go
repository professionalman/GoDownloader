//go:build windows

package process

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTree is an injectable processTree recording lifecycle calls.
type fakeTree struct {
	mu         sync.Mutex
	setupErr   error
	attachErr  error
	onAttach   func()
	closed     int
	terminated int
}

func (f *fakeTree) setup(*exec.Cmd) error { return f.setupErr }
func (f *fakeTree) attach(context.Context, *exec.Cmd) error {
	if f.onAttach != nil {
		f.onAttach()
	}
	return f.attachErr
}
func (f *fakeTree) terminate() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.terminated++
	return nil
}
func (f *fakeTree) close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	return nil
}
func (f *fakeTree) closeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func supervisorWith(tree processTree, factoryErr error) *Supervisor {
	s := NewSupervisor()
	s.treeFactory = func() (processTree, error) {
		if factoryErr != nil {
			return nil, factoryErr
		}
		return tree, nil
	}
	return s
}

// noDoneCtx has a deadline in the past but never signals Done, exercising the supervisor's own deadline check.
type noDoneCtx struct{ context.Context }

func (noDoneCtx) Deadline() (time.Time, bool) { return time.Now().Add(-time.Second), true }
func (noDoneCtx) Done() <-chan struct{}       { return nil }
func (noDoneCtx) Err() error                  { return nil }

func TestManagedProcessAccessorsWithoutCommandCov(t *testing.T) {
	exited := ""
	tree := &fakeTree{}
	spec := ProcessSpec{ID: "p1", JobID: "j1", Tool: "ffmpeg", Purpose: "mux"}
	p := newManagedProcess(spec, nil, tree, func(id string) { exited = id })
	if p.ID() != "p1" || p.JobID() != "j1" || p.Tool() != "ffmpeg" || p.Purpose() != "mux" || p.PID() != 0 || p.Cmd() != nil {
		t.Fatalf("accessors wrong: %+v", p.Info())
	}
	info := p.Info()
	if info.State != StateRunning || info.ExitedAt != nil || info.Terminated {
		t.Fatalf("info before exit = %+v", info)
	}
	if err := p.Terminate(); err != nil {
		t.Fatal(err)
	}
	_ = p.Terminate()
	if tree.terminated != 1 || !p.WasTerminated() {
		t.Fatalf("terminate count = %d", tree.terminated)
	}
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	info = p.Info()
	if info.State != StateTerminated || info.ExitedAt == nil || !info.Terminated || exited != "p1" || tree.closeCount() != 1 {
		t.Fatalf("info after wait = %+v exited=%q closes=%d", info, exited, tree.closeCount())
	}
	// Info returns a copy of the exit time.
	*info.ExitedAt = time.Time{}
	if p.Info().ExitedAt.IsZero() {
		t.Fatal("Info must copy ExitedAt")
	}

	q := newManagedProcess(ProcessSpec{ID: "p2"}, &exec.Cmd{}, nil, nil)
	if q.PID() != 0 {
		t.Fatal("unstarted cmd must report PID 0")
	}
}

func TestStartOwnedValidationAndSetupFailuresCov(t *testing.T) {
	ctx := context.Background()
	if _, err := NewSupervisor().StartOwned(ctx, helperCmd("exit-code", "0"), ProcessSpec{}); err == nil || !strings.Contains(err.Error(), "ID cannot be empty") {
		t.Fatalf("empty id err %v", err)
	}

	closed := NewSupervisor()
	if err := closed.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := closed.StartOwned(ctx, helperCmd("exit-code", "0"), ProcessSpec{ID: "x"}); !errors.Is(err, ErrSupervisorClosed) {
		t.Fatalf("closed err %v", err)
	}

	factoryErr := errors.New("no job objects")
	if _, err := supervisorWith(nil, factoryErr).StartOwned(ctx, helperCmd("exit-code", "0"), ProcessSpec{ID: "x"}); !errors.Is(err, factoryErr) || !strings.Contains(err.Error(), "create process tree") {
		t.Fatalf("factory err %v", err)
	}

	setupTree := &fakeTree{setupErr: errors.New("setup boom")}
	if _, err := supervisorWith(setupTree, nil).StartOwned(ctx, helperCmd("exit-code", "0"), ProcessSpec{ID: "x"}); err == nil || !strings.Contains(err.Error(), "setup process tree: setup boom") || setupTree.closeCount() != 1 {
		t.Fatalf("setup err %v closes=%d", err, setupTree.closeCount())
	}

	startTree := &fakeTree{}
	missing := exec.Command(filepath.Join(t.TempDir(), "does-not-exist.exe"))
	if _, err := supervisorWith(startTree, nil).StartOwned(ctx, missing, ProcessSpec{ID: "x", Tool: "faketool"}); err == nil || !strings.Contains(err.Error(), "start process faketool") || startTree.closeCount() != 1 {
		t.Fatalf("start err %v closes=%d", err, startTree.closeCount())
	}
}

func TestStartOwnedAttachCancellationIsReturnedUnwrappedCov(t *testing.T) {
	tree := &fakeTree{attachErr: context.Canceled}
	s := supervisorWith(tree, nil)
	cmd := helperCmd("sleep")
	_, err := s.StartOwned(context.Background(), cmd, ProcessSpec{ID: "x"})
	if err != context.Canceled {
		t.Fatalf("err = %v", err)
	}
	if errors.Is(err, ErrProcessTreeAttach) || tree.closeCount() != 1 || s.ActiveCount() != 0 {
		t.Fatalf("closes=%d active=%d", tree.closeCount(), s.ActiveCount())
	}
	if cmd.ProcessState == nil {
		t.Fatal("child must have been killed and reaped")
	}
}

func TestStartOwnedCancelledDuringAttachCov(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tree := &fakeTree{onAttach: cancel}
	s := supervisorWith(tree, nil)
	cmd := helperCmd("sleep")
	proc, err := s.StartOwned(ctx, cmd, ProcessSpec{ID: "x"})
	if proc != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("proc=%v err=%v", proc, err)
	}
	if tree.terminated != 1 || tree.closeCount() != 1 || s.ActiveCount() != 0 || cmd.ProcessState == nil {
		t.Fatalf("terminated=%d closes=%d active=%d", tree.terminated, tree.closeCount(), s.ActiveCount())
	}
}

func TestStartOwnedRacesWithShutdownCov(t *testing.T) {
	tree := &fakeTree{}
	s := supervisorWith(tree, nil)
	tree.onAttach = func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
	}
	cmd := helperCmd("sleep")
	proc, err := s.StartOwned(context.Background(), cmd, ProcessSpec{ID: "x"})
	if proc != nil || !errors.Is(err, ErrSupervisorClosed) {
		t.Fatalf("proc=%v err=%v", proc, err)
	}
	if tree.terminated != 1 || cmd.ProcessState == nil || s.ActiveCount() != 0 {
		t.Fatalf("terminated=%d active=%d", tree.terminated, s.ActiveCount())
	}
}

func TestDuplicateIDTerminateAndShutdownBranchesCov(t *testing.T) {
	tree := &fakeTree{}
	s := supervisorWith(tree, nil)
	proc, err := s.StartOwned(context.Background(), helperCmd("sleep"), ProcessSpec{ID: "dup", Tool: "t", Purpose: "download"})
	if err != nil {
		t.Fatal(err)
	}
	if proc.PID() <= 0 || proc.Cmd() == nil {
		t.Fatalf("pid=%d", proc.PID())
	}
	if _, err := s.StartOwned(context.Background(), helperCmd("sleep"), ProcessSpec{ID: "dup"}); !errors.Is(err, ErrProcessAlreadyRunning) || !strings.Contains(err.Error(), "dup") {
		t.Fatalf("duplicate err %v", err)
	}
	if err := s.Terminate("nope"); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("unknown terminate err %v", err)
	}
	if list := s.List(); len(list) != 1 || list[0].ID != "dup" || list[0].Purpose != "download" {
		t.Fatalf("list = %+v", list)
	}

	// Nobody reaps the process, so Shutdown cannot finish: first via an already-cancelled context...
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Shutdown(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled shutdown err %v", err)
	}
	if !proc.WasTerminated() {
		t.Fatal("shutdown must terminate the process")
	}
	// ...then via the supervisor's own deadline check.
	if err := s.Shutdown(noDoneCtx{context.Background()}); err == nil || !strings.Contains(err.Error(), "timed out with 1 active processes") {
		t.Fatalf("deadline shutdown err %v", err)
	}

	_ = proc.Wait()
	if s.ActiveCount() != 0 || s.Get("dup") != nil {
		t.Fatal("Wait must unregister the process")
	}
	if proc.State() != StateTerminated {
		t.Fatalf("state = %s", proc.State())
	}
}

func TestWindowsTreeGuardsCov(t *testing.T) {
	tree, err := newProcessTree()
	if err != nil {
		t.Fatal(err)
	}
	defer tree.close()
	if err := tree.setup(nil); err == nil || err.Error() != "cmd is nil" {
		t.Fatalf("setup(nil) err %v", err)
	}
	if err := tree.attach(context.Background(), nil); err == nil || err.Error() != "process is nil" {
		t.Fatalf("attach(nil) err %v", err)
	}
	if err := tree.attach(context.Background(), &exec.Cmd{}); err == nil || err.Error() != "process is nil" {
		t.Fatalf("attach(unstarted) err %v", err)
	}
}

func TestWindowsTreeAttachAbortsBeforeResumeWhenCancelledCov(t *testing.T) {
	tree, err := newProcessTree()
	if err != nil {
		t.Fatal(err)
	}
	cmd := helperCmd("exit-code", "0")
	if err := tree.setup(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := tree.attach(ctx, cmd); !errors.Is(err, context.Canceled) {
		t.Fatalf("attach err %v", err)
	}
	// Closing the job (KILL_ON_JOB_CLOSE) kills the still-suspended child.
	if err := tree.close(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if cmd.ProcessState == nil || cmd.ProcessState.Success() {
		t.Fatalf("suspended child should have been killed, state=%v", cmd.ProcessState)
	}
}
