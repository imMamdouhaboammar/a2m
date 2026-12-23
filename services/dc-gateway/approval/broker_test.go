package approval

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClassifyAction(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()

	// Create a symlink inside ws pointing outside to verify symlink escape detection.
	linkPath := filepath.Join(ws, "escape")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Fatalf("symlink failed: %v", err)
	}

	cases := []struct {
		name        string
		tool        string
		args        string
		allowedDirs []string
		want        ActionClass
	}{
		// Read-only tools
		{"read_file", "read_file", `{"path":"/etc/passwd"}`, []string{ws}, ClassReadOnly},
		{"list_directory", "list_directory", `{"path":"/tmp"}`, []string{ws}, ClassReadOnly},
		{"start_search", "start_search", `{"pattern":"foo"}`, []string{ws}, ClassReadOnly},
		{"capabilities_search", "capabilities_search", `{"query":"git"}`, []string{ws}, ClassReadOnly},
		{"skills_find", "skills_find", `{"query":"debug"}`, []string{ws}, ClassReadOnly},
		{"skills_read", "skills_read", `{"name":"ui"}`, []string{ws}, ClassReadOnly},
		{"query_symbols", "query_symbols", `{"query":"Broker"}`, []string{ws}, ClassReadOnly},
		{"session_ledger", "session_ledger", `{"session_id":"s1"}`, []string{ws}, ClassReadOnly},
		{"session_recall", "session_recall", `{"obs_id":"obs_1"}`, []string{ws}, ClassReadOnly},
		{"status", "status", `{}`, []string{ws}, ClassReadOnly},
		{"ledger", "ledger", `{}`, []string{ws}, ClassReadOnly},
		{"recall", "recall", `{}`, []string{ws}, ClassReadOnly},

		// Mutating workspace tools (auto-approved when strictly inside allowedDirs)
		{"write_inside", "write_file", fmt.Sprintf(`{"path":%q,"content":"hi"}`, filepath.Join(ws, "a.txt")), []string{ws}, ClassMutatingWorkspace},
		{"write_relative_inside", "write_file", `{"path":"sub/b.txt","content":"hi"}`, []string{ws}, ClassMutatingWorkspace},
		{"edit_inside", "edit_block", fmt.Sprintf(`{"file_path":%q}`, filepath.Join(ws, "a.txt")), []string{ws}, ClassMutatingWorkspace},
		{"move_inside_no_overwrite", "move_file", fmt.Sprintf(`{"source":%q,"destination":%q}`, filepath.Join(ws, "a.txt"), filepath.Join(ws, "b.txt")), []string{ws}, ClassMutatingWorkspace},
		{"shell_safe_go_test", "start_process", fmt.Sprintf(`{"command":"go test ./...","cwd":%q}`, ws), []string{ws}, ClassMutatingWorkspace},
		{"shell_safe_git_push", "start_process", `{"command":"git push origin feat/my-branch"}`, []string{ws}, ClassMutatingWorkspace},

		// Requires approval: writes outside allowedDirs / traversal / symlink escape / missing allowedDirs
		{"write_outside", "write_file", fmt.Sprintf(`{"path":%q}`, filepath.Join(outside, "evil.txt")), []string{ws}, ClassRequiresApproval},
		{"write_traversal", "write_file", `{"path":"../escape.txt"}`, []string{ws}, ClassRequiresApproval},
		{"write_symlink_escape", "write_file", fmt.Sprintf(`{"path":%q}`, filepath.Join(linkPath, "pwn.txt")), []string{ws}, ClassRequiresApproval},
		{"write_no_allowed_dirs", "write_file", fmt.Sprintf(`{"path":%q}`, filepath.Join(ws, "a.txt")), nil, ClassRequiresApproval},
		{"write_no_path", "write_file", `{"content":"oops"}`, []string{ws}, ClassRequiresApproval},
		{"move_dest_outside", "move_file", fmt.Sprintf(`{"source":%q,"destination":%q}`, filepath.Join(ws, "a.txt"), filepath.Join(outside, "b.txt")), []string{ws}, ClassRequiresApproval},

		// Requires approval: overwrite transfers
		{"move_overwrite_bool", "move_file", fmt.Sprintf(`{"source":%q,"destination":%q,"overwrite":true}`, filepath.Join(ws, "a.txt"), filepath.Join(ws, "b.txt")), []string{ws}, ClassRequiresApproval},
		{"transfer_overwrite_mode", "transfer_file", fmt.Sprintf(`{"source":%q,"destination":%q,"mode":"overwrite"}`, filepath.Join(ws, "a.txt"), filepath.Join(ws, "b.txt")), []string{ws}, ClassRequiresApproval},

		// Requires approval: destructive shell patterns
		{"shell_rm_rf", "start_process", `{"command":"rm -rf /tmp/foo"}`, []string{ws}, ClassRequiresApproval},
		{"shell_rm_fr", "start_process", `{"command":"rm -fr build"}`, []string{ws}, ClassRequiresApproval},
		{"shell_rm_r_f", "start_process", `{"command":"rm -r -f ./dist"}`, []string{ws}, ClassRequiresApproval},
		{"shell_git_push_force", "start_process", `{"command":"git push --force origin main"}`, []string{ws}, ClassRequiresApproval},
		{"shell_git_push_f", "start_process", `{"command":"git push origin main -f"}`, []string{ws}, ClassRequiresApproval},
		{"shell_git_push_lease", "start_process", `{"command":"git push --force-with-lease origin feat"}`, []string{ws}, ClassRequiresApproval},
		{"shell_sudo", "start_process", `{"command":"sudo apt-get update"}`, []string{ws}, ClassRequiresApproval},
		{"shell_mkfs", "start_process", `{"command":"mkfs.ext4 /dev/sdb1"}`, []string{ws}, ClassRequiresApproval},
		{"shell_dd", "start_process", `{"command":"dd if=/dev/zero of=/dev/sda bs=1M"}`, []string{ws}, ClassRequiresApproval},
		{"shell_cwd_outside", "start_process", fmt.Sprintf(`{"command":"ls","cwd":%q}`, outside), []string{ws}, ClassRequiresApproval},
		{"shell_chmod_r_777", "start_process", `{"command":"chmod -R 777 /var/www"}`, []string{ws}, ClassRequiresApproval},

		// External MCP calls
		{"ext_mutating_create", "ext_github_create_issue", `{"title":"bug"}`, []string{ws}, ClassRequiresApproval},
		{"ext_mutating_delete", "ext_db_delete_row", `{"id":1}`, []string{ws}, ClassRequiresApproval},
		{"ext_ambiguous_fails_closed", "ext_custom_action", `{}`, []string{ws}, ClassRequiresApproval},
		{"ext_mixed_read_and_delete", "ext_repo_get_and_delete", `{}`, []string{ws}, ClassRequiresApproval},
		{"ext_read_only_list", "ext_github_list_issues", `{}`, []string{ws}, ClassReadOnly},

		// Unknown / config tools fail closed
		{"set_config_value", "set_config_value", `{"key":"allowedDirectories"}`, []string{ws}, ClassRequiresApproval},
		{"unknown_tool", "mystery_op", `{}`, []string{ws}, ClassRequiresApproval},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyAction(tc.tool, []byte(tc.args), tc.allowedDirs)
			if got != tc.want {
				t.Fatalf("ClassifyAction(%q, %s) = %q, want %q", tc.tool, tc.args, got, tc.want)
			}
		})
	}
}

func TestBrokerProposeRespondClaim(t *testing.T) {
	dir := t.TempDir()
	b, err := NewBroker(dir)
	if err != nil {
		t.Fatalf("NewBroker failed: %v", err)
	}

	baseTime := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	b.now = func() time.Time { return baseTime }

	var callbackCalled bool
	var callbackID string
	b.OnProposal = func(p *Proposal) {
		callbackCalled = true
		callbackID = p.RequestID
		// Ensure calling back into broker from callback does not deadlock.
		_ = b.PendingCount(p.SessionID)
	}

	args := []byte(`{"command":"rm -rf /tmp/old"}`)
	schema := []byte(`{"type":"object","properties":{"command":{"type":"string"}}}`)
	p, err := b.Propose("sess_1", "start_process", args, schema, "destructive shell command")
	if err != nil {
		t.Fatalf("Propose failed: %v", err)
	}
	if !callbackCalled || callbackID != p.RequestID {
		t.Fatalf("OnProposal callback did not fire with expected ID: called=%v id=%q want=%q", callbackCalled, callbackID, p.RequestID)
	}

	wantArgsHash := sha256.Sum256(args)
	if p.ArgsSHA256 != hex.EncodeToString(wantArgsHash[:]) {
		t.Fatalf("ArgsSHA256 = %q, want %q", p.ArgsSHA256, hex.EncodeToString(wantArgsHash[:]))
	}
	wantSchemaHash := sha256.Sum256(schema)
	if p.SchemaSHA256 != hex.EncodeToString(wantSchemaHash[:]) {
		t.Fatalf("SchemaSHA256 = %q, want %q", p.SchemaSHA256, hex.EncodeToString(wantSchemaHash[:]))
	}

	exp, err := time.Parse(time.RFC3339Nano, p.ExpiresAt)
	if err != nil {
		t.Fatalf("parse ExpiresAt: %v", err)
	}
	if !exp.Equal(baseTime.Add(4 * time.Hour)) {
		t.Fatalf("ExpiresAt = %v, want %v", exp, baseTime.Add(4*time.Hour))
	}

	if got := b.PendingCount("sess_1"); got != 1 {
		t.Fatalf("PendingCount = %d, want 1", got)
	}
	if got := len(b.ListPending("sess_2")); got != 0 {
		t.Fatalf("ListPending(sess_2) = %d, want 0", got)
	}

	// File must be persisted with 0600 permissions.
	info, err := os.Stat(filepath.Join(dir, p.RequestID+".json"))
	if err != nil {
		t.Fatalf("proposal file missing: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("proposal file perm = %o, want 0600", perm)
	}

	// Claiming while pending fails.
	if err := b.ClaimApproved(p.RequestID, "sess_1", "start_process", args, schema); !errors.Is(err, ErrProposalPending) {
		t.Fatalf("ClaimApproved while pending = %v, want ErrProposalPending", err)
	}

	// Invalid decision fails.
	if _, err := b.Respond(p.RequestID, "maybe", ""); !errors.Is(err, ErrInvalidDecision) {
		t.Fatalf("Respond invalid = %v, want ErrInvalidDecision", err)
	}

	// Approve succeeds.
	approved, err := b.Respond(p.RequestID, "approve", "looks safe")
	if err != nil {
		t.Fatalf("Respond approve failed: %v", err)
	}
	if approved.Status != StatusApproved || approved.Note != "looks safe" {
		t.Fatalf("unexpected approved proposal: %+v", approved)
	}

	// Second Respond on already-decided proposal fails.
	if _, err := b.Respond(p.RequestID, "deny", "too late"); !errors.Is(err, ErrProposalAlreadyDecided) {
		t.Fatalf("second Respond = %v, want ErrProposalAlreadyDecided", err)
	}

	// Binding mismatches fail without consuming the proposal.
	if err := b.ClaimApproved(p.RequestID, "sess_OTHER", "start_process", args, schema); !errors.Is(err, ErrBindingMismatch) {
		t.Fatalf("session mismatch = %v, want ErrBindingMismatch", err)
	}
	if err := b.ClaimApproved(p.RequestID, "sess_1", "write_file", args, schema); !errors.Is(err, ErrBindingMismatch) {
		t.Fatalf("tool mismatch = %v, want ErrBindingMismatch", err)
	}
	if err := b.ClaimApproved(p.RequestID, "sess_1", "start_process", []byte(`{"command":"rm -rf /"}`), schema); !errors.Is(err, ErrBindingMismatch) {
		t.Fatalf("args mismatch = %v, want ErrBindingMismatch", err)
	}
	if err := b.ClaimApproved(p.RequestID, "sess_1", "start_process", args, []byte(`{"type":"string"}`)); !errors.Is(err, ErrBindingMismatch) {
		t.Fatalf("schema mismatch = %v, want ErrBindingMismatch", err)
	}

	// Exact claim succeeds once.
	if err := b.ClaimApproved(p.RequestID, "sess_1", "start_process", args, schema); err != nil {
		t.Fatalf("ClaimApproved exact failed: %v", err)
	}

	// Second claim fails (at-most-once).
	if err := b.ClaimApproved(p.RequestID, "sess_1", "start_process", args, schema); !errors.Is(err, ErrProposalAlreadyClaimed) {
		t.Fatalf("second ClaimApproved = %v, want ErrProposalAlreadyClaimed", err)
	}

	// Reload from disk confirms claimed state persisted.
	b2, err := NewBroker(dir)
	if err != nil {
		t.Fatalf("reload NewBroker failed: %v", err)
	}
	if err := b2.ClaimApproved(p.RequestID, "sess_1", "start_process", args, schema); !errors.Is(err, ErrProposalAlreadyClaimed) {
		t.Fatalf("reloaded ClaimApproved = %v, want ErrProposalAlreadyClaimed", err)
	}
}

func TestBrokerConcurrentAtMostOnceClaim(t *testing.T) {
	b, err := NewBroker(t.TempDir())
	if err != nil {
		t.Fatalf("NewBroker failed: %v", err)
	}
	args := []byte(`{"x":1}`)
	schema := []byte(`{"type":"object"}`)
	p, err := b.Propose("sess_c", "ext_api_deploy", args, schema, "deploy")
	if err != nil {
		t.Fatalf("Propose failed: %v", err)
	}
	if _, err := b.Respond(p.RequestID, "approve", ""); err != nil {
		t.Fatalf("Respond failed: %v", err)
	}

	const workers = 16
	var wins int32
	var wg sync.WaitGroup
	wg.Add(workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			<-start
			if err := b.ClaimApproved(p.RequestID, "sess_c", "ext_api_deploy", args, schema); err == nil {
				atomic.AddInt32(&wins, 1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if wins != 1 {
		t.Fatalf("concurrent claim wins = %d, want 1", wins)
	}
}

func TestBrokerExpiryDenyAndRevoke(t *testing.T) {
	b, err := NewBroker(t.TempDir())
	if err != nil {
		t.Fatalf("NewBroker failed: %v", err)
	}
	now := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	b.now = func() time.Time { return now }

	args := []byte(`{"a":1}`)
	schema := []byte(`{}`)

	// Deny flow
	pDeny, err := b.Propose("sess_a", "ext_x_delete", args, schema, "delete")
	if err != nil {
		t.Fatalf("Propose deny failed: %v", err)
	}
	if _, err := b.Respond(pDeny.RequestID, "deny", "no"); err != nil {
		t.Fatalf("Respond deny failed: %v", err)
	}
	if err := b.ClaimApproved(pDeny.RequestID, "sess_a", "ext_x_delete", args, schema); !errors.Is(err, ErrProposalDenied) {
		t.Fatalf("ClaimApproved denied = %v, want ErrProposalDenied", err)
	}

	// Expiry on Respond
	pExp1, err := b.Propose("sess_a", "ext_x_write", args, schema, "write")
	if err != nil {
		t.Fatalf("Propose exp1 failed: %v", err)
	}
	// Expiry on ClaimApproved
	pExp2, err := b.Propose("sess_a", "ext_x_write", args, schema, "write2")
	if err != nil {
		t.Fatalf("Propose exp2 failed: %v", err)
	}
	if _, err := b.Respond(pExp2.RequestID, "approve", ""); err != nil {
		t.Fatalf("Respond exp2 failed: %v", err)
	}

	// Revoke session leaves other session untouched
	pRevPend, err := b.Propose("sess_rev", "ext_x_write", args, schema, "rev pending")
	if err != nil {
		t.Fatalf("Propose rev1 failed: %v", err)
	}
	pRevApp, err := b.Propose("sess_rev", "ext_x_write", args, schema, "rev approved")
	if err != nil {
		t.Fatalf("Propose rev2 failed: %v", err)
	}
	if _, err := b.Respond(pRevApp.RequestID, "approve", ""); err != nil {
		t.Fatalf("Respond rev2 failed: %v", err)
	}
	pOther, err := b.Propose("sess_keep", "ext_x_write", args, schema, "keep")
	if err != nil {
		t.Fatalf("Propose keep failed: %v", err)
	}

	b.RevokeSession("sess_rev")
	if b.PendingCount("sess_rev") != 0 {
		t.Fatalf("expected 0 pending for revoked session")
	}
	if err := b.ClaimApproved(pRevApp.RequestID, "sess_rev", "ext_x_write", args, schema); !errors.Is(err, ErrProposalRevoked) {
		t.Fatalf("ClaimApproved revoked = %v, want ErrProposalRevoked", err)
	}
	if _, err := b.Respond(pRevPend.RequestID, "approve", ""); !errors.Is(err, ErrProposalAlreadyDecided) {
		t.Fatalf("Respond revoked pending = %v, want ErrProposalAlreadyDecided", err)
	}
	if b.PendingCount("sess_keep") != 1 || pOther.Status != StatusPending {
		t.Fatalf("unrelated session proposal was affected by RevokeSession")
	}

	// Advance clock past 4h TTL
	now = now.Add(4*time.Hour + time.Second)
	if _, err := b.Respond(pExp1.RequestID, "approve", ""); !errors.Is(err, ErrProposalExpired) {
		t.Fatalf("Respond expired = %v, want ErrProposalExpired", err)
	}
	if err := b.ClaimApproved(pExp2.RequestID, "sess_a", "ext_x_write", args, schema); !errors.Is(err, ErrProposalExpired) {
		t.Fatalf("ClaimApproved expired = %v, want ErrProposalExpired", err)
	}
	if got := b.PendingCount(""); got != 0 {
		t.Fatalf("PendingCount after expiry = %d, want 0", got)
	}
	if _, err := b.Respond("apr_000000000000000000000000", "approve", ""); !errors.Is(err, ErrProposalNotFound) {
		t.Fatalf("Respond unknown = %v, want ErrProposalNotFound", err)
	}
}
