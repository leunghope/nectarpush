package db

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Real-process interruption tests: the parent starts this test binary again as
// a helper process with NP_R2_KILL_HELPER=1. The helper arms migrationTestHook
// (the in-package test-only observation point) for one exact migration/step,
// runs a real ApplyMigrations, writes a ready file when the pause point is
// reached and sleeps there until the parent sends SIGKILL. The migration
// therefore dies exactly between statements, with no cleanup and no chance to
// update bookkeeping beyond what production code already wrote.

const (
	round2KillHelperEnv      = "NP_R2_KILL_HELPER"
	round2KillDBURLEnv       = "NP_R2_KILL_DB_URL"
	round2KillStageEnv       = "NP_R2_KILL_STAGE"
	round2KillMigrationEnv   = "NP_R2_KILL_MIGRATION"
	round2KillStepEnv        = "NP_R2_KILL_STEP"
	round2KillReadyFileEnv   = "NP_R2_KILL_READY_FILE"
	round2KillPauseSleepTime = 10 * time.Minute
)

type round2KillPause struct {
	URL       string
	Stage     string
	Migration string
	Step      int
	ReadyFile string
}

type round2KillPauseInfo struct {
	Stage     string `json:"stage"`
	Engine    string `json:"engine"`
	Migration string `json:"migration"`
	Step      int    `json:"step"`
	Total     int    `json:"total"`
	PID       int    `json:"pid"`
}

type round2KillOutcome struct {
	Pause       round2KillPauseInfo
	ChildOutput string
	ExitState   string
}

// TestRound2MigrationKillHelper is not a normal test: it is the child process
// body used by round2SpawnKillAtPause. When the helper environment variable is
// absent it skips immediately so ordinary test runs ignore it.
func TestRound2MigrationKillHelper(t *testing.T) {
	if os.Getenv(round2KillHelperEnv) != "1" {
		t.Skip("helper subprocess for real SIGKILL migration interruption tests (driven by parent tests)")
	}
	dbURL := strings.TrimSpace(os.Getenv(round2KillDBURLEnv))
	stage := strings.TrimSpace(os.Getenv(round2KillStageEnv))
	migration := strings.TrimSpace(os.Getenv(round2KillMigrationEnv))
	stepValue := strings.TrimSpace(os.Getenv(round2KillStepEnv))
	readyFile := strings.TrimSpace(os.Getenv(round2KillReadyFileEnv))
	if dbURL == "" || stage == "" || migration == "" || readyFile == "" {
		t.Fatalf("kill helper missing environment: url=%q stage=%q migration=%q ready=%q", dbURL, stage, migration, readyFile)
	}
	step := 0
	if stepValue != "" {
		parsed, err := strconv.Atoi(stepValue)
		if err != nil {
			t.Fatalf("parse %s=%q: %v", round2KillStepEnv, stepValue, err)
		}
		step = parsed
	}

	var once sync.Once
	migrationTestHook = func(hookStage, hookEngine, hookMigration string, hookStep, hookTotal int) {
		if hookStage != stage || hookMigration != migration {
			return
		}
		if step > 0 && hookStep != step {
			return
		}
		once.Do(func() {
			info := round2KillPauseInfo{
				Stage:     hookStage,
				Engine:    hookEngine,
				Migration: hookMigration,
				Step:      hookStep,
				Total:     hookTotal,
				PID:       os.Getpid(),
			}
			payload, err := json.Marshal(info)
			if err != nil {
				t.Fatalf("marshal pause info: %v", err)
			}
			tmp := readyFile + ".tmp"
			if err := os.WriteFile(tmp, payload, 0o644); err != nil {
				t.Fatalf("write ready file: %v", err)
			}
			if err := os.Rename(tmp, readyFile); err != nil {
				t.Fatalf("publish ready file: %v", err)
			}
			// Hold the migration process here until the parent sends SIGKILL.
			// SIGKILL cannot be caught, so no deferred cleanup runs.
			time.Sleep(round2KillPauseSleepTime)
		})
	}
	defer func() { migrationTestHook = nil }()

	handle, _, err := OpenDatabaseWithEngine(dbURL)
	if err != nil {
		t.Fatalf("helper open database: %v", err)
	}
	status, applyErr := ApplyMigrations(context.Background(), handle)
	if applyErr != nil || status.Pending != 0 {
		t.Fatalf("helper ApplyMigrations returned before pause point: status=%q err=%v", status.String(), applyErr)
	}
	t.Fatalf("helper ApplyMigrations completed without hitting pause stage=%q migration=%q step=%d", stage, migration, step)
}

// round2SpawnKillAtPause runs the helper as a real child process, waits until
// it reports reaching the deterministic pause point and then terminates it with
// SIGKILL (exec.Cmd.Process.Kill on Unix). It returns only after the child has
// been reaped, asserting that it was killed rather than exiting normally.
func round2SpawnKillAtPause(t *testing.T, cfg round2KillPause, timeout time.Duration) round2KillOutcome {
	t.Helper()
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if cfg.ReadyFile == "" {
		cfg.ReadyFile = t.TempDir() + "/migration-kill-ready.json"
	}
	_ = os.Remove(cfg.ReadyFile)

	cmd := exec.Command(os.Args[0], "-test.run=^TestRound2MigrationKillHelper$", "-test.v", "-test.count=1", "-test.timeout=5m")
	filtered := make([]string, 0, len(os.Environ())+6)
	managed := map[string]bool{
		round2KillHelperEnv:    true,
		round2KillDBURLEnv:     true,
		round2KillStageEnv:     true,
		round2KillMigrationEnv: true,
		round2KillStepEnv:      true,
		round2KillReadyFileEnv: true,
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if managed[key] {
			continue
		}
		filtered = append(filtered, entry)
	}
	filtered = append(filtered,
		round2KillHelperEnv+"=1",
		round2KillDBURLEnv+"="+cfg.URL,
		round2KillStageEnv+"="+cfg.Stage,
		round2KillMigrationEnv+"="+cfg.Migration,
		round2KillStepEnv+"="+strconv.Itoa(cfg.Step),
		round2KillReadyFileEnv+"="+cfg.ReadyFile,
	)
	cmd.Env = filtered
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output

	if err := cmd.Start(); err != nil {
		t.Fatalf("start kill helper: %v", err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	deadline := time.Now().Add(timeout)
	var payload []byte
	for {
		data, err := os.ReadFile(cfg.ReadyFile)
		if err == nil && len(data) > 0 {
			payload = data
			break
		}
		select {
		case waitErr := <-waitCh:
			t.Fatalf("kill helper exited before reaching pause %s/%s step %d: err=%v\n%s",
				cfg.Stage, cfg.Migration, cfg.Step, waitErr, output.String())
		default:
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			waitErrIgnored := <-waitCh
			_ = waitErrIgnored
			t.Fatalf("timed out after %s waiting for pause %s/%s step %d\n%s",
				timeout, cfg.Stage, cfg.Migration, cfg.Step, output.String())
		}
		time.Sleep(15 * time.Millisecond)
	}
	var info round2KillPauseInfo
	if err := json.Unmarshal(payload, &info); err != nil {
		_ = cmd.Process.Kill()
		waitErrIgnored := <-waitCh
		_ = waitErrIgnored
		t.Fatalf("parse ready payload %q: %v", string(payload), err)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("SIGKILL kill helper pid %d: %v", info.PID, err)
	}
	waitErr := <-waitCh
	if waitErr == nil {
		t.Fatalf("kill helper exited cleanly although it reported pausing at %+v", info)
	}
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) {
		t.Fatalf("kill helper wait error type = %T (%v), want *exec.ExitError from SIGKILL", waitErr, waitErr)
	}
	exitState := exitErr.String()
	if !strings.Contains(strings.ToLower(exitState), "signal: killed") {
		t.Fatalf("kill helper was not terminated by SIGKILL: %q\n%s", exitState, output.String())
	}
	t.Logf("real process interruption: child pid %d paused at stage=%s engine=%s migration=%s step=%d/%d, then killed (%s)",
		info.PID, info.Stage, info.Engine, info.Migration, info.Step, info.Total, exitState)
	return round2KillOutcome{Pause: info, ChildOutput: output.String(), ExitState: exitState}
}

func (o round2KillOutcome) String() string {
	return fmt.Sprintf("stage=%s engine=%s migration=%s step=%d/%d pid=%d exit=%s",
		o.Pause.Stage, o.Pause.Engine, o.Pause.Migration, o.Pause.Step, o.Pause.Total, o.Pause.PID, o.ExitState)
}
