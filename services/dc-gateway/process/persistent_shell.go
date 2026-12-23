package process

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ShellOpStatus represents the lifecycle state of an async persistent-shell operation.
type ShellOpStatus string

const (
	ShellOpRunning   ShellOpStatus = "running"
	ShellOpCompleted ShellOpStatus = "completed"
	ShellOpFailed    ShellOpStatus = "failed"
	ShellOpCancelled ShellOpStatus = "cancelled"
	ShellOpTimedOut  ShellOpStatus = "timed_out"
)

// ShellExecResult is the structured result of a command run in a persistent shell.
type ShellExecResult struct {
	ShellID          string `json:"shell_id"`
	Success          bool   `json:"success"`
	ExitCode         int    `json:"exit_code"`
	Output           string `json:"output"`
	WorkingDirectory string `json:"working_directory"`
	DurationMs       int64  `json:"duration_ms"`
	Error            string `json:"error,omitempty"`
}

// ShellOperation tracks an asynchronous command execution in a persistent shell.
type ShellOperation struct {
	OperationID string           `json:"operation_id"`
	ShellID     string           `json:"shell_id"`
	Command     string           `json:"command"`
	Status      ShellOpStatus    `json:"status"`
	StartedAt   time.Time        `json:"started_at"`
	FinishedAt  *time.Time       `json:"finished_at,omitempty"`
	Result      *ShellExecResult `json:"result,omitempty"`
	cancelCh    chan struct{}
	cancelOnce  sync.Once
}

func (op *ShellOperation) cancel() {
	op.cancelOnce.Do(func() {
		close(op.cancelCh)
	})
}

type persistentShell struct {
	id       string
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	linesCh  chan string
	doneCh   chan struct{}
	cwd      string
	execMu   sync.Mutex
	stateMu  sync.RWMutex
	closed   bool
	closeErr error
}

// PersistentShellManager owns named persistent shells and async operation records.
type PersistentShellManager struct {
	shells     map[string]*persistentShell
	operations map[string]*ShellOperation
	supervisor *Supervisor
	mu         sync.RWMutex
}

func NewPersistentShellManager(sup *Supervisor) *PersistentShellManager {
	return &PersistentShellManager{
		shells:     make(map[string]*persistentShell),
		operations: make(map[string]*ShellOperation),
		supervisor: sup,
	}
}

func randomHexToken(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func sanitizedShellEnv() []string {
	var env []string
	for _, entry := range os.Environ() {
		key := entry
		if idx := strings.IndexByte(entry, '='); idx != -1 {
			key = entry[:idx]
		}
		if key == "BASH_ENV" || key == "ENV" || strings.EqualFold(key, "DC_AUTH_TOKEN") || strings.EqualFold(key, "CONTROL_PLANE_API_KEY") {
			continue
		}
		env = append(env, entry)
	}
	return env
}

func startPersistentShell(id string, initialCwd string) (*persistentShell, error) {
	if initialCwd == "" {
		if wd, err := os.Getwd(); err == nil {
			initialCwd = wd
		}
	}
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("powershell.exe", "-NoExit", "-NoProfile", "-Command", "-")
	} else {
		bashPath := "/bin/bash"
		if _, err := os.Stat(bashPath); err != nil {
			bashPath = "sh"
		}
		cmd = exec.Command(bashPath, "--noprofile", "--norc")
	}
	cmd.Dir = initialCwd
	cmd.Env = sanitizedShellEnv()
	setProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("persistent shell stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("persistent shell stdout pipe: %w", err)
	}
	cmd.Stderr = cmd.Stdout

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("start persistent shell: %w", err)
	}

	ps := &persistentShell{
		id:      id,
		cmd:     cmd,
		stdin:   stdin,
		linesCh: make(chan string, 4096),
		doneCh:  make(chan struct{}),
		cwd:     initialCwd,
	}

	go func() {
		defer close(ps.doneCh)
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			select {
			case ps.linesCh <- line:
			default:
				// Drop oldest line if consumer falls behind under extreme output.
				select {
				case <-ps.linesCh:
				default:
				}
				ps.linesCh <- line
			}
		}
		err := cmd.Wait()
		ps.stateMu.Lock()
		ps.closed = true
		ps.closeErr = err
		ps.stateMu.Unlock()
	}()

	return ps, nil
}

func (ps *persistentShell) isAlive() bool {
	ps.stateMu.RLock()
	defer ps.stateMu.RUnlock()
	return !ps.closed
}

func (ps *persistentShell) close() {
	ps.stateMu.Lock()
	alreadyClosed := ps.closed
	ps.closed = true
	ps.stateMu.Unlock()
	if !alreadyClosed {
		_ = ps.stdin.Close()
		if ps.cmd != nil && ps.cmd.Process != nil {
			_ = killProcessGroup(ps.cmd.Process.Pid, getProcessGroupID(ps.cmd.Process.Pid), true)
		}
	}
}

func (m *PersistentShellManager) getOrCreate(shellID string, initialCwd string) (*persistentShell, error) {
	if strings.TrimSpace(shellID) == "" {
		shellID = "main"
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if existing, ok := m.shells[shellID]; ok && existing.isAlive() {
		return existing, nil
	}
	ps, err := startPersistentShell(shellID, initialCwd)
	if err != nil {
		return nil, err
	}
	m.shells[shellID] = ps
	return ps, nil
}

func (m *PersistentShellManager) validateCommand(command string) error {
	if strings.TrimSpace(command) == "" {
		return fmt.Errorf("command must not be empty")
	}
	if m.supervisor != nil {
		m.supervisor.mu.RLock()
		blocked := m.supervisor.blockedCommands
		m.supervisor.mu.RUnlock()
		lowerCmd := strings.ToLower(strings.TrimSpace(command))
		for b := range blocked {
			if b != "" && strings.Contains(lowerCmd, b) {
				return fmt.Errorf("command blocked by security policy: %s", b)
			}
		}
	}
	return nil
}

// Exec runs a command synchronously inside the named persistent shell, preserving cwd and env vars.
func (m *PersistentShellManager) Exec(shellID, command, cwd string, timeoutMs int) (*ShellExecResult, error) {
	return m.execWithCancel(shellID, command, cwd, timeoutMs, nil)
}

func (m *PersistentShellManager) execWithCancel(shellID, command, cwd string, timeoutMs int, cancelCh <-chan struct{}) (*ShellExecResult, error) {
	if err := m.validateCommand(command); err != nil {
		return nil, err
	}
	if strings.TrimSpace(shellID) == "" {
		shellID = "main"
	}
	if timeoutMs <= 0 {
		timeoutMs = DefaultTimeoutMs
	}
	if timeoutMs > MaxProcessWaitMs {
		timeoutMs = MaxProcessWaitMs
	}

	ps, err := m.getOrCreate(shellID, cwd)
	if err != nil {
		return nil, err
	}

	ps.execMu.Lock()
	defer ps.execMu.Unlock()

	// Drain any stale unread lines before starting the next command.
drainLoop:
	for {
		select {
		case <-ps.linesCh:
		default:
			break drainLoop
		}
	}

	start := time.Now()
	token := randomHexToken(12)
	prefix := fmt.Sprintf("__A2M_DONE_%s__", token)

	var script strings.Builder
	if strings.TrimSpace(cwd) != "" {
		cleanDir := filepath.Clean(cwd)
		if runtime.GOOS == "windows" {
			script.WriteString(fmt.Sprintf("Set-Location -LiteralPath '%s'\n", strings.ReplaceAll(cleanDir, "'", "''")))
		} else {
			script.WriteString(fmt.Sprintf("cd -- '%s'\n", strings.ReplaceAll(cleanDir, "'", `'\''`)))
		}
	}
	script.WriteString(command)
	script.WriteString("\n")
	if runtime.GOOS == "windows" {
		script.WriteString(fmt.Sprintf("$__a2m_rc = if ($LASTEXITCODE -ne $null) { $LASTEXITCODE } elseif ($?) { 0 } else { 1 }; Write-Output (\"%s\" + $__a2m_rc + \"__\" + (Get-Location).Path + \"__\")\n", prefix))
	} else {
		script.WriteString(fmt.Sprintf("__a2m_rc=$?; printf '\\n%s%%d__%%s__\\n' \"$__a2m_rc\" \"$PWD\"\n", prefix))
	}

	if _, err := io.WriteString(ps.stdin, script.String()); err != nil {
		ps.close()
		return nil, fmt.Errorf("write to persistent shell failed: %w", err)
	}

	timer := time.NewTimer(time.Duration(timeoutMs) * time.Millisecond)
	defer timer.Stop()

	var outLines []string
	totalChars := 0
	truncated := false

	for {
		select {
		case line := <-ps.linesCh:
			if idx := strings.Index(line, prefix); idx != -1 {
				if idx > 0 {
					outLines = append(outLines, line[:idx])
				}
				rest := line[idx+len(prefix):]
				exitCode := 0
				reportedCwd := ps.cwd
				if parts := strings.SplitN(rest, "__", 3); len(parts) >= 2 {
					if parsed, err := strconv.Atoi(parts[0]); err == nil {
						exitCode = parsed
					}
					if parts[1] != "" {
						reportedCwd = parts[1]
					}
				}
				ps.stateMu.Lock()
				ps.cwd = reportedCwd
				ps.stateMu.Unlock()

				output := strings.Join(outLines, "\n")
				if truncated {
					output += "\n... [output truncated at 2MB limit]"
				}
				res := &ShellExecResult{
					ShellID:          shellID,
					Success:          exitCode == 0,
					ExitCode:         exitCode,
					Output:           output,
					WorkingDirectory: reportedCwd,
					DurationMs:       time.Since(start).Milliseconds(),
				}
				if exitCode != 0 {
					res.Error = fmt.Sprintf("command exited with status %d", exitCode)
				}
				return res, nil
			}
			if !truncated {
				if totalChars+len(line)+1 > MaxWaitOutputChars {
					truncated = true
				} else {
					outLines = append(outLines, line)
					totalChars += len(line) + 1
				}
			}

		case <-timer.C:
			// Timeout: recycle shell to guarantee clean state for next command.
			ps.close()
			return &ShellExecResult{
				ShellID:          shellID,
				Success:          false,
				ExitCode:         -1,
				Output:           strings.Join(outLines, "\n"),
				WorkingDirectory: ps.cwd,
				DurationMs:       time.Since(start).Milliseconds(),
				Error:            fmt.Sprintf("command timed out after %dms (shell recycled)", timeoutMs),
			}, nil

		case <-cancelCh:
			ps.close()
			return &ShellExecResult{
				ShellID:          shellID,
				Success:          false,
				ExitCode:         -1,
				Output:           strings.Join(outLines, "\n"),
				WorkingDirectory: ps.cwd,
				DurationMs:       time.Since(start).Milliseconds(),
				Error:            "command cancelled (shell recycled)",
			}, nil

		case <-ps.doneCh:
			return &ShellExecResult{
				ShellID:          shellID,
				Success:          false,
				ExitCode:         -1,
				Output:           strings.Join(outLines, "\n"),
				WorkingDirectory: ps.cwd,
				DurationMs:       time.Since(start).Milliseconds(),
				Error:            "persistent shell exited unexpectedly (will respawn on next command)",
			}, nil
		}
	}
}

// ExecAsync launches a command asynchronously and returns an operation_id immediately.
func (m *PersistentShellManager) ExecAsync(shellID, command, cwd string, timeoutMs int) (*ShellOperation, error) {
	if err := m.validateCommand(command); err != nil {
		return nil, err
	}
	if strings.TrimSpace(shellID) == "" {
		shellID = "main"
	}
	opID := "op_" + randomHexToken(8)
	op := &ShellOperation{
		OperationID: opID,
		ShellID:     shellID,
		Command:     command,
		Status:      ShellOpRunning,
		StartedAt:   time.Now().UTC(),
		cancelCh:    make(chan struct{}),
	}

	m.mu.Lock()
	m.operations[opID] = op
	m.mu.Unlock()

	go func() {
		res, err := m.execWithCancel(shellID, command, cwd, timeoutMs, op.cancelCh)
		now := time.Now().UTC()
		m.mu.Lock()
		defer m.mu.Unlock()
		op.FinishedAt = &now
		if err != nil {
			op.Status = ShellOpFailed
			op.Result = &ShellExecResult{
				ShellID:  shellID,
				Success:  false,
				ExitCode: -1,
				Error:    err.Error(),
			}
			return
		}
		op.Result = res
		select {
		case <-op.cancelCh:
			op.Status = ShellOpCancelled
		default:
			if res.Success {
				op.Status = ShellOpCompleted
			} else if strings.Contains(res.Error, "timed out") {
				op.Status = ShellOpTimedOut
			} else {
				op.Status = ShellOpFailed
			}
		}
	}()

	return op, nil
}

// Poll returns the current snapshot of an asynchronous shell operation.
func (m *PersistentShellManager) Poll(opID string) (*ShellOperation, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	op, ok := m.operations[opID]
	if !ok {
		return nil, false
	}
	cp := ShellOperation{
		OperationID: op.OperationID,
		ShellID:     op.ShellID,
		Command:     op.Command,
		Status:      op.Status,
		StartedAt:   op.StartedAt,
		FinishedAt:  op.FinishedAt,
		Result:      op.Result,
	}
	return &cp, true
}

// Cancel requests cancellation of a running async shell operation.
func (m *PersistentShellManager) Cancel(opID string) error {
	m.mu.RLock()
	op, ok := m.operations[opID]
	m.mu.RUnlock()
	if !ok {
		return fmt.Errorf("unknown operation_id: %s", opID)
	}
	op.cancel()
	return nil
}

// ListShells returns active shell IDs and their tracked working directories.
func (m *PersistentShellManager) ListShells() []map[string]interface{} {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]map[string]interface{}, 0, len(m.shells))
	for id, ps := range m.shells {
		ps.stateMu.RLock()
		out = append(out, map[string]interface{}{
			"shell_id":          id,
			"alive":             !ps.closed,
			"working_directory": ps.cwd,
		})
		ps.stateMu.RUnlock()
	}
	return out
}

// CloseAll shuts down all persistent shells cleanly.
func (m *PersistentShellManager) CloseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, ps := range m.shells {
		ps.close()
		delete(m.shells, id)
	}
}
