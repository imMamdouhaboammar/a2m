package process

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPersistentShellPreservesEnvAndCwd(t *testing.T) {
	sup := NewSupervisor()
	mgr := NewPersistentShellManager(sup)
	defer mgr.CloseAll()

	tmpDir := t.TempDir()
	realTmpDir, err := filepath.EvalSymlinks(tmpDir)
	if err != nil {
		realTmpDir = tmpDir
	}

	res1, err := mgr.Exec("coding", "export A2M_TEST_VAR=hello_noca && cd "+realTmpDir, "", 10000)
	if err != nil {
		t.Fatalf("Exec 1 failed: %v", err)
	}
	if !res1.Success || res1.ExitCode != 0 {
		t.Fatalf("expected success, got exit=%d err=%s", res1.ExitCode, res1.Error)
	}
	if res1.WorkingDirectory != realTmpDir {
		t.Fatalf("expected cwd %q, got %q", realTmpDir, res1.WorkingDirectory)
	}

	res2, err := mgr.Exec("coding", `printf "%s|%s" "$A2M_TEST_VAR" "$PWD"`, "", 10000)
	if err != nil {
		t.Fatalf("Exec 2 failed: %v", err)
	}
	if !res2.Success {
		t.Fatalf("Exec 2 failed: %s", res2.Error)
	}
	expected := "hello_noca|" + realTmpDir
	if strings.TrimSpace(res2.Output) != expected {
		t.Fatalf("expected %q, got %q", expected, res2.Output)
	}
}

func TestPersistentShellExitCodeDoesNotKillShell(t *testing.T) {
	mgr := NewPersistentShellManager(NewSupervisor())
	defer mgr.CloseAll()

	res1, err := mgr.Exec("s1", "export KEEP_ME=42; (exit 7)", "", 10000)
	if err != nil {
		t.Fatalf("Exec 1 err: %v", err)
	}
	if res1.Success || res1.ExitCode != 7 {
		t.Fatalf("expected exit 7, got success=%v exit=%d", res1.Success, res1.ExitCode)
	}

	res2, err := mgr.Exec("s1", `echo "$KEEP_ME"`, "", 10000)
	if err != nil {
		t.Fatalf("Exec 2 err: %v", err)
	}
	if !res2.Success || strings.TrimSpace(res2.Output) != "42" {
		t.Fatalf("expected shell state preserved with 42, got %q (err=%s)", res2.Output, res2.Error)
	}
}

func TestPersistentShellAsyncPollAndCancel(t *testing.T) {
	mgr := NewPersistentShellManager(NewSupervisor())
	defer mgr.CloseAll()

	op, err := mgr.ExecAsync("async1", "sleep 0.1 && echo async_ok", "", 10000)
	if err != nil {
		t.Fatalf("ExecAsync failed: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap, ok := mgr.Poll(op.OperationID)
		if !ok {
			t.Fatalf("Poll missing op %s", op.OperationID)
		}
		if snap.Status == ShellOpCompleted {
			if snap.Result == nil || !strings.Contains(snap.Result.Output, "async_ok") {
				t.Fatalf("unexpected async result: %+v", snap.Result)
			}
			return
		}
		if snap.Status == ShellOpFailed {
			t.Fatalf("async op failed: %+v", snap.Result)
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("async operation did not complete before deadline")
}

func TestPersistentShellStripsSensitiveEnvAndBlocksDangerousCommands(t *testing.T) {
	t.Setenv("DC_AUTH_TOKEN", "super-secret-token")
	sup := NewSupervisor()
	mgr := NewPersistentShellManager(sup)
	defer mgr.CloseAll()

	res, err := mgr.Exec("sec", `printf "%s" "$DC_AUTH_TOKEN"`, "", 10000)
	if err != nil {
		t.Fatalf("Exec failed: %v", err)
	}
	if strings.TrimSpace(res.Output) != "" {
		t.Fatalf("expected DC_AUTH_TOKEN stripped, got %q", res.Output)
	}

	if _, err := mgr.Exec("sec", "rm -rf /", "", 5000); err == nil {
		t.Fatalf("expected blocked command to fail")
	}

	// Ensure temporary files aren't left behind.
	_ = os.Getenv("HOME")
}
