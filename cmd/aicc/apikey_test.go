// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/catalog"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/httpapi"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

func cfgLoaderForDSN(dsn string) func() (config.Config, error) {
	return func() (config.Config, error) {
		return config.Config{DatabaseURL: dsn}, nil
	}
}

func TestAPIKeyValidationRefusesBadInputBeforeDatabase(t *testing.T) {
	t.Parallel()

	noDB := func() (config.Config, error) {
		t.Fatal("database config should not be loaded when arguments are invalid")
		return config.Config{}, nil
	}

	t.Run("missing subcommand", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if err := execAPIKey(context.Background(), nil, noDB, &out, &errBuf); err == nil {
			t.Fatal("expected error for missing subcommand")
		}
	})

	t.Run("unknown subcommand", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if err := execAPIKey(context.Background(), []string{"revoke"}, noDB, &out, &errBuf); err == nil {
			t.Fatal("expected error for unknown subcommand")
		}
	})

	t.Run("missing name", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		err := execAPIKey(context.Background(), []string{"create", "-scopes", "config:read"}, noDB, &out, &errBuf)
		if err == nil {
			t.Fatal("expected error when -name is omitted")
		}
	})

	t.Run("blank name", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		err := execAPIKey(context.Background(), []string{"create", "-name", "   ", "-scopes", "config:read"}, noDB, &out, &errBuf)
		if err == nil {
			t.Fatal("expected error when -name is whitespace")
		}
	})

	t.Run("name over maxLength in runes", func(t *testing.T) {
		for _, bad := range []string{strings.Repeat("a", 129), strings.Repeat("中", 129)} {
			var out, errBuf bytes.Buffer
			err := execAPIKey(context.Background(), []string{"create", "-name", bad, "-scopes", "config:read"}, noDB, &out, &errBuf)
			if err == nil {
				t.Fatalf("expected error for %d-rune name", len([]rune(bad)))
			}
		}
	})

	t.Run("empty or missing scopes", func(t *testing.T) {
		for _, args := range [][]string{
			{"create", "-name", "bootstrap"},
			{"create", "-name", "bootstrap", "-scopes", ""},
			{"create", "-name", "bootstrap", "-scopes", " , "},
			{"create", "-name", "bootstrap", "-scopes", "config:read,"},
		} {
			var out, errBuf bytes.Buffer
			if err := execAPIKey(context.Background(), args, noDB, &out, &errBuf); err == nil {
				t.Fatalf("expected error for args %v", args)
			}
		}
	})

	t.Run("unknown scope lists valid scopes", func(t *testing.T) {
		for _, bad := range []string{"flows:write", "all", "*", "keys:manage,bogus:scope"} {
			var out, errBuf bytes.Buffer
			err := execAPIKey(context.Background(), []string{"create", "-name", "bootstrap", "-scopes", bad}, noDB, &out, &errBuf)
			if err == nil {
				t.Fatalf("expected error for -scopes %q", bad)
			}
			for _, want := range []string{"config:write", "keys:manage", "calls:create"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error for %q does not list valid scope %q: %v", bad, want, err)
				}
			}
		}
	})

	t.Run("existing -out file refused before database", func(t *testing.T) {
		existing := filepath.Join(t.TempDir(), "existing.key")
		if err := os.WriteFile(existing, []byte("keep-me"), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		err := execAPIKey(context.Background(), []string{
			"create", "-name", "bootstrap", "-scopes", "keys:manage", "-out", existing,
		}, noDB, &out, &errBuf)
		if err == nil {
			t.Fatal("expected error when -out path already exists")
		}
		got, err := os.ReadFile(existing)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "keep-me" {
			t.Fatalf("existing file was modified: got %q", string(got))
		}
	})
}

// End-to-end headless path against a fresh, empty database (no users at all):
//  1. `aicc apikey create` migrates and issues a 3-scope bootstrap key.
//  2. Bearer requests inside those scopes return 200; outside return 403 INSUFFICIENT_SCOPE.
//  3. The bootstrap key issues a narrower key via POST /api-keys and is then
//     revoked via POST /api-keys/{keyId}/revoke — no account, no cookie.
//  4. The stored row holds only the SHA-256 digest (never the secret), and an
//     audit row records the CLI issuance without leaking the secret.
func TestAPIKeyCreateHeadlessBootstrapAndScopeEnforcement(t *testing.T) {
	dsn := testdb.ScratchDSN(t, "apikey_headless")
	ctx := context.Background()

	var stdout, stderr bytes.Buffer
	err := execAPIKey(ctx, []string{
		"create",
		"-name", "bootstrap",
		"-scopes", "keys:manage,config:read,config:write",
		"-json",
	}, cfgLoaderForDSN(dsn), &stdout, &stderr)
	if err != nil {
		t.Fatalf("apikey create: %v (stderr: %s)", err, stderr.String())
	}

	var created api.APIKeyCreated
	if err := json.Unmarshal(stdout.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal -json output: %v\nraw: %s", err, stdout.String())
	}
	if created.ID == uuid.Nil {
		t.Fatal("created key has nil id")
	}
	if created.Name != "bootstrap" {
		t.Errorf("name = %q, want bootstrap", created.Name)
	}
	if created.Status != api.APIKeyStatusENABLED {
		t.Errorf("status = %q, want ENABLED", created.Status)
	}
	if created.Secret == "" {
		t.Fatal("secret is empty")
	}
	if created.KeyPrefix != created.Secret[:8] {
		t.Errorf("keyPrefix = %q, want %q", created.KeyPrefix, created.Secret[:8])
	}
	wantScopes := []string{"config:read", "config:write", "keys:manage"}
	if !slices.Equal(created.Scopes, wantScopes) {
		t.Errorf("scopes = %v, want %v", created.Scopes, wantScopes)
	}

	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)

	// Confirm the database has zero user accounts.
	var userCount int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&userCount); err != nil {
		t.Fatalf("count users: %v", err)
	}
	if userCount != 0 {
		t.Fatalf("users count = %d, want 0", userCount)
	}

	// Confirm the stored row holds only the SHA-256 digest and no creating user.
	var keyHash []byte
	var createdBy *uuid.UUID
	var keyPrefix string
	if err := st.Pool.QueryRow(ctx,
		`SELECT key_hash, key_prefix, created_by FROM api_keys WHERE id = $1`, created.ID,
	).Scan(&keyHash, &keyPrefix, &createdBy); err != nil {
		t.Fatalf("query api_keys: %v", err)
	}
	wantHash := sha256.Sum256([]byte(created.Secret))
	if !bytes.Equal(keyHash, wantHash[:]) {
		t.Fatalf("stored key_hash does not match SHA-256 of secret")
	}
	if bytes.Contains(keyHash, []byte(created.Secret)) {
		t.Fatal("stored key_hash contains plaintext secret")
	}
	if createdBy != nil {
		t.Errorf("created_by = %v, want NULL", createdBy)
	}
	if keyPrefix != created.KeyPrefix {
		t.Errorf("stored key_prefix = %q, want %q", keyPrefix, created.KeyPrefix)
	}

	// Confirm the audit row exists, identifies the CLI actor, and never holds the secret.
	var auditAction, targetKind, targetID, subjectName, detailText string
	var actorID *uuid.UUID
	var subjectKind *string
	if err := st.Pool.QueryRow(ctx,
		`SELECT action, target_kind, target_id, actor_id, subject_kind, subject_name, detail::text
		 FROM audit_logs
		 WHERE target_id = $1`, created.ID.String(),
	).Scan(&auditAction, &targetKind, &targetID, &actorID, &subjectKind, &subjectName, &detailText); err != nil {
		t.Fatalf("query audit_logs: %v", err)
	}
	if auditAction != "CLI apikey create" {
		t.Errorf("audit action = %q, want %q", auditAction, "CLI apikey create")
	}
	if targetKind != "key" || targetID != created.ID.String() {
		t.Errorf("audit target = (%q, %q), want (key, %s)", targetKind, targetID, created.ID)
	}
	if actorID != nil || subjectKind != nil {
		t.Errorf("audit actor_id=%v subject_kind=%v, want both NULL", actorID, subjectKind)
	}
	if !strings.HasPrefix(subjectName, "cli") {
		t.Errorf("audit subject_name = %q, want prefix cli", subjectName)
	}
	if strings.Contains(detailText, created.Secret) {
		t.Fatal("audit detail contains plaintext secret")
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(detailText), &detail); err != nil {
		t.Fatalf("unmarshal audit detail: %v", err)
	}
	if actor, _ := detail["actor"].(string); !strings.HasPrefix(actor, "cli") {
		t.Errorf("audit detail.actor = %q, want prefix cli", actor)
	}
	if detail["name"] != "bootstrap" {
		t.Errorf("audit detail.name = %v, want bootstrap", detail["name"])
	}

	// Mount the real HTTP API on this zero-user database.
	srv := httpapi.New(config.Config{SessionCookie: "aicc_session", SessionTTL: time.Hour}, httpapi.Deps{
		Auth:    auth.NewService(st.Queries, time.Hour),
		Catalog: catalog.NewService(st.Catalog(), nil, st.Catalog()),
		Flows:   st.Flows(),
		Ledger:  st.Ledger(),
		Auditor: st.Ledger(),
		Keys:    httpapi.APIKeys{APIKeyStore: st.APIKeys()},
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	doReq := func(method, path, bearer, body string) (*http.Response, []byte) {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, ts.URL+path, r)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return resp, data
	}

	// Operations inside the key's scopes (config:read) -> 200.
	resp, body := doReq(http.MethodGet, "/api/v1/dids", created.Secret, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/dids with bootstrap key: status %d, body: %s", resp.StatusCode, body)
	}
	resp, body = doReq(http.MethodGet, "/api/v1/flows", created.Secret, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/flows with bootstrap key: status %d, body: %s", resp.StatusCode, body)
	}

	// Operation outside the key's scopes (audit:read) -> 403 INSUFFICIENT_SCOPE.
	resp, body = doReq(http.MethodGet, "/api/v1/audit-logs", created.Secret, "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /api/v1/audit-logs without audit:read: status %d, body: %s", resp.StatusCode, body)
	}
	var errResp struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &errResp); err != nil {
		t.Fatalf("unmarshal 403 body: %v", err)
	}
	if errResp.Error.Code != "INSUFFICIENT_SCOPE" {
		t.Errorf("403 error code = %q, want INSUFFICIENT_SCOPE", errResp.Error.Code)
	}

	// Bootstrap key issues a narrower key through POST /api-keys (including audit:read
	// so we can also confirm GET /api/v1/audit-logs reads the CLI row cleanly).
	resp, body = doReq(http.MethodPost, "/api/v1/api-keys", created.Secret,
		`{"name":"reader","scopes":["config:read","audit:read"]}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/api-keys with bootstrap key: status %d, body: %s", resp.StatusCode, body)
	}
	var narrow api.APIKeyCreated
	if err := json.Unmarshal(body, &narrow); err != nil {
		t.Fatalf("unmarshal narrow key: %v", err)
	}

	// Narrower key reads flows (200) and audit logs (200), cannot manage keys (403).
	resp, body = doReq(http.MethodGet, "/api/v1/flows", narrow.Secret, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/flows with narrow key: status %d, body: %s", resp.StatusCode, body)
	}
	resp, body = doReq(http.MethodGet, "/api/v1/audit-logs", narrow.Secret, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/audit-logs with narrow key: status %d, body: %s", resp.StatusCode, body)
	}
	var auditList api.AuditEntryList
	if err := json.Unmarshal(body, &auditList); err != nil {
		t.Fatalf("unmarshal audit logs: %v", err)
	}
	foundCLI := false
	for _, entry := range auditList.Items {
		if entry.Action == "CLI apikey create" && entry.TargetID == created.ID.String() {
			foundCLI = true
			break
		}
	}
	if !foundCLI {
		t.Errorf("CLI audit row not found in GET /api/v1/audit-logs: %+v", auditList.Items)
	}
	resp, _ = doReq(http.MethodPost, "/api/v1/api-keys", narrow.Secret,
		`{"name":"nope","scopes":["config:read"]}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST /api/v1/api-keys with narrow key: status %d, want 403", resp.StatusCode)
	}

	// Revoke the bootstrap key through POST /api/v1/api-keys/{keyId}/revoke.
	resp, body = doReq(http.MethodPost, "/api/v1/api-keys/"+created.ID.String()+"/revoke", created.Secret, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/api-keys/{keyId}/revoke: status %d, body: %s", resp.StatusCode, body)
	}

	// Revoked bootstrap key is rejected (401), while the narrower key still works (200).
	resp, _ = doReq(http.MethodGet, "/api/v1/flows", created.Secret, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked bootstrap key: status %d, want 401", resp.StatusCode)
	}
	resp, _ = doReq(http.MethodGet, "/api/v1/flows", narrow.Secret, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("narrow key after bootstrap revocation: status %d, want 200", resp.StatusCode)
	}

	// Once the old "bootstrap" key is revoked, creating a new key named "bootstrap" succeeds.
	stdout.Reset()
	stderr.Reset()
	if err := execAPIKey(ctx, []string{
		"create", "-name", "bootstrap", "-scopes", "config:read",
	}, cfgLoaderForDSN(dsn), &stdout, &stderr); err != nil {
		t.Fatalf("re-creating revoked name should succeed: %v", err)
	}
}

func TestAPIKeyCreateOutFilePermissionsAndSecretRedaction(t *testing.T) {
	dsn := testdb.ScratchDSN(t, "apikey_out")
	ctx := context.Background()
	dir := t.TempDir()

	// Plain text output with -out: file has 0600 and exact secret; stdout omits secret.
	secretFile := filepath.Join(dir, "bootstrap.key")
	var stdout, stderr bytes.Buffer
	err := execAPIKey(ctx, []string{
		"create", "-name", "bootstrap", "-scopes", "keys:manage,config:read", "-out", secretFile,
	}, cfgLoaderForDSN(dsn), &stdout, &stderr)
	if err != nil {
		t.Fatalf("apikey create -out: %v (stderr: %s)", err, stderr.String())
	}

	info, err := os.Stat(secretFile)
	if err != nil {
		t.Fatalf("stat secret file: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("secret file mode = %04o, want 0600", got)
	}
	secretBytes, err := os.ReadFile(secretFile)
	if err != nil {
		t.Fatalf("read secret file: %v", err)
	}
	secret := string(secretBytes)
	if secret == "" || strings.ContainsAny(secret, " \t\r\n") {
		t.Fatalf("secret file should hold only the raw secret, got %q", secret)
	}
	if strings.Contains(stdout.String(), secret) {
		t.Fatalf("stdout leaked secret when -out was set:\n%s", stdout.String())
	}
	if strings.Contains(stderr.String(), secret) {
		t.Fatalf("stderr leaked secret when -out was set:\n%s", stderr.String())
	}
	for _, want := range []string{"id:", "name:", "bootstrap", "prefix:", secret[:8], "scopes:", "config:read, keys:manage", "out:", secretFile} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("stdout missing %q:\n%s", want, stdout.String())
		}
	}

	// Confirm the written secret actually authenticates against the store.
	st, err := store.Open(ctx, dsn, 2)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if _, err := st.APIKeys().Authenticate(ctx, secret); err != nil {
		t.Fatalf("secret from -out file failed to authenticate: %v", err)
	}

	// -out on an existing path is refused and stores nothing.
	stdout.Reset()
	stderr.Reset()
	if err := execAPIKey(ctx, []string{
		"create", "-name", "second", "-scopes", "config:read", "-out", secretFile,
	}, cfgLoaderForDSN(dsn), &stdout, &stderr); err == nil {
		t.Fatal("expected error when -out path already exists")
	}
	keys, err := st.APIKeys().List(ctx)
	if err != nil {
		t.Fatalf("list keys: %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("key count = %d, want 1 (existing -out must store nothing)", len(keys))
	}

	// -out combined with -json writes secret to file and omits secret from JSON stdout.
	jsonSecretFile := filepath.Join(dir, "reader.key")
	stdout.Reset()
	stderr.Reset()
	err = execAPIKey(ctx, []string{
		"create", "-name", "reader", "-scopes", "config:read", "-out", jsonSecretFile, "-json",
	}, cfgLoaderForDSN(dsn), &stdout, &stderr)
	if err != nil {
		t.Fatalf("apikey create -out -json: %v", err)
	}
	jsonSecretBytes, err := os.ReadFile(jsonSecretFile)
	if err != nil {
		t.Fatalf("read json secret file: %v", err)
	}
	jsonSecret := string(jsonSecretBytes)
	if strings.Contains(stdout.String(), jsonSecret) {
		t.Fatalf("-json with -out leaked secret to stdout:\n%s", stdout.String())
	}
	var parsed map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal -out -json stdout: %v\nraw: %s", err, stdout.String())
	}
	if _, hasSecret := parsed["secret"]; hasSecret {
		t.Fatalf("-json with -out must not include secret field: %s", stdout.String())
	}
	if parsed["name"] != "reader" {
		t.Errorf("parsed name = %v, want reader", parsed["name"])
	}
}

func TestAPIKeyCreateRefusesDuplicateLiveNameAndBadInputStoresNothing(t *testing.T) {
	dsn := testdb.ScratchDSN(t, "apikey_dup")
	ctx := context.Background()

	// First migrate an empty database and verify refused inputs store nothing.
	st, err := store.Open(ctx, dsn, 2)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	for _, args := range [][]string{
		{"create", "-name", "bad-scope", "-scopes", "flows:write"},
		{"create", "-name", "no-scope", "-scopes", ""},
		{"create", "-name", strings.Repeat("x", 129), "-scopes", "config:read"},
		{"create", "-scopes", "config:read"},
	} {
		var out, errBuf bytes.Buffer
		if err := execAPIKey(ctx, args, cfgLoaderForDSN(dsn), &out, &errBuf); err == nil {
			t.Fatalf("expected error for args %v", args)
		}
	}
	keys, err := st.APIKeys().List(ctx)
	if err != nil {
		t.Fatalf("list keys: %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("expected 0 keys after refused invocations, got %d", len(keys))
	}

	// Create a live key named "bootstrap", then confirm a second creation with
	// the same name is refused and creates neither a DB row nor an -out file.
	var out, errBuf bytes.Buffer
	if err := execAPIKey(ctx, []string{
		"create", "-name", "bootstrap", "-scopes", "keys:manage",
	}, cfgLoaderForDSN(dsn), &out, &errBuf); err != nil {
		t.Fatalf("first create: %v", err)
	}
	for _, want := range []string{"id:", "name:", "bootstrap", "prefix:", "scopes:", "keys:manage", "secret:"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("terminal output missing %q:\n%s", want, out.String())
		}
	}

	dupOut := filepath.Join(t.TempDir(), "should-not-exist.key")
	out.Reset()
	errBuf.Reset()
	err = execAPIKey(ctx, []string{
		"create", "-name", "bootstrap", "-scopes", "config:read", "-out", dupOut,
	}, cfgLoaderForDSN(dsn), &out, &errBuf)
	if err == nil {
		t.Fatal("expected duplicate live key name to be refused")
	}
	if _, statErr := os.Stat(dupOut); !os.IsNotExist(statErr) {
		t.Fatalf("-out file should not be created when duplicate name is refused (stat err: %v)", statErr)
	}
	keys, err = st.APIKeys().List(ctx)
	if err != nil {
		t.Fatalf("list keys: %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("key count = %d, want 1", len(keys))
	}

	// A 128-character multi-byte name is accepted (matches contract maxLength).
	out.Reset()
	errBuf.Reset()
	if err := execAPIKey(ctx, []string{
		"create", "-name", strings.Repeat("密", 128), "-scopes", "config:read",
	}, cfgLoaderForDSN(dsn), &out, &errBuf); err != nil {
		t.Fatalf("128-rune name should succeed: %v", err)
	}
}
