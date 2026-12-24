// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

// runWithStdin runs one command line with the file at stdinPath as its standard
// input and returns everything it wrote to stdout, stderr and the log. The
// returned error is what main would print.
func runWithStdin(t *testing.T, stdinPath string, args ...string) (string, error) {
	t.Helper()
	stdin, err := os.Open(stdinPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	output, err := os.Create(filepath.Join(t.TempDir(), "output"))
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()

	oldStdin, oldStdout, oldStderr, oldLog := os.Stdin, os.Stdout, os.Stderr, log.Writer()
	os.Stdin, os.Stdout, os.Stderr = stdin, output, output
	log.SetOutput(output)
	_, runErr := dispatch(args, os.Stdout, os.Stderr)
	os.Stdin, os.Stdout, os.Stderr = oldStdin, oldStdout, oldStderr
	log.SetOutput(oldLog)

	written, err := os.ReadFile(output.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(written), runErr
}

func stdinFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// passwordDatabase gives the commands a migrated database of their own.
func passwordDatabase(t *testing.T) (*store.Store, *auth.Service) {
	t.Helper()
	dsn := testdb.ScratchDSN(t, "password_stdin")
	t.Setenv("AICC_DATABASE_URL", dsn)
	st, err := store.Open(context.Background(), dsn, 2)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(context.Background(), nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return st, auth.NewService(st.Queries, 0)
}

const initialPassword = "initial-password"

func createLogin(t *testing.T, svc *auth.Service, username string) {
	t.Helper()
	_, err := svc.CreateUser(context.Background(), auth.NewUser{
		Username: username, Password: initialPassword, Role: auth.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("create %s: %v", username, err)
	}
}

func TestPasswordStdinSignsIn(t *testing.T) {
	_, svc := passwordDatabase(t)

	cases := []struct {
		name  string
		stdin string
		want  string
	}{
		{"newline", "correct horse\n", "correct horse"},
		{"CRLF", "correct horse\r\n", "correct horse"},
		{"no line ending", "correct horse", "correct horse"},
		{"one line ending only", "correct horse\n\n", "correct horse\n"},
		{"leading and trailing spaces", "  correct horse  \n", "  correct horse  "},
		{"quotes, dollar and non-ASCII", "a\"b'c $HOME 密码 ü\n", "a\"b'c $HOME 密码 ü"},
	}
	for _, command := range []string{"useradd", "passwd"} {
		for i, c := range cases {
			t.Run(command+"/"+c.name, func(t *testing.T) {
				username := fmt.Sprintf("%s-%d", command, i)
				if command == "passwd" {
					createLogin(t, svc, username)
				}

				output, err := runWithStdin(t, stdinFile(t, c.stdin),
					command, "-username", username, "-password-stdin")
				if err != nil {
					t.Fatalf("%s: %v (output: %s)", command, err, output)
				}

				if _, _, err := svc.Login(context.Background(), username, c.want, "", netip.Addr{}); err != nil {
					t.Errorf("sign in: %v", err)
				}
				if strings.Contains(output, strings.TrimSpace(c.want)) {
					t.Errorf("the output holds the password: %q", output)
				}
			})
		}

		// A control: the -password flag works as it did.
		t.Run(command+"/-password", func(t *testing.T) {
			username := command + "-flag"
			if command == "passwd" {
				createLogin(t, svc, username)
			}
			output, err := runWithStdin(t, os.DevNull,
				command, "-username", username, "-password", "given-as-a-flag")
			if err != nil {
				t.Fatalf("%s: %v (output: %s)", command, err, output)
			}
			if _, _, err := svc.Login(context.Background(), username, "given-as-a-flag", "", netip.Addr{}); err != nil {
				t.Errorf("sign in: %v", err)
			}
		})
	}
}

func TestPasswordStdinRefusals(t *testing.T) {
	st, svc := passwordDatabase(t)
	createLogin(t, svc, "kept")
	keptHash := func(t *testing.T) string {
		t.Helper()
		user, err := st.Queries.GetUserByUsername(context.Background(), "kept")
		if err != nil {
			t.Fatal(err)
		}
		return user.PasswordHash
	}

	const fromStdin, fromFlag, tooShort = "from-stdin-secret", "from-flag-secret", "zq7!Kp4"
	cases := []struct {
		name      string
		stdinPath string
		flags     []string
		wantErr   string
	}{
		{"empty stdin", os.DevNull, []string{"-password-stdin"}, "password are required"},
		{"unreadable stdin", t.TempDir(), []string{"-password-stdin"}, "from standard input"},
		{"seven characters", stdinFile(t, tooShort+"\n"), []string{"-password-stdin"}, "at least 8 characters"},
		{"both flags", stdinFile(t, fromStdin+"\n"), []string{"-password", fromFlag, "-password-stdin"}, "not both"},
		{"empty -password beside -password-stdin", stdinFile(t, fromStdin+"\n"), []string{"-password", "", "-password-stdin"}, "not both"},
		{"neither flag", stdinFile(t, fromStdin+"\n"), nil, "password are required"},
		{"value after -password-stdin", stdinFile(t, fromStdin+"\n"), []string{"-password-stdin", "true", "-role", "AGENT"}, "unexpected argument"},
		{"unquoted -password", os.DevNull, []string{"-password", "unquoted", fromFlag, "-role", "AGENT"}, "unexpected argument"},
	}
	for _, command := range []string{"useradd", "passwd"} {
		for i, c := range cases {
			t.Run(command+"/"+c.name, func(t *testing.T) {
				username := "kept"
				if command == "useradd" {
					username = fmt.Sprintf("refused-%d", i)
				}
				before := keptHash(t)

				output, err := runWithStdin(t, c.stdinPath,
					append([]string{command, "-username", username}, c.flags...)...)
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("error = %v, want one holding %q", err, c.wantErr)
				}
				for _, secret := range []string{fromStdin, fromFlag, tooShort} {
					if strings.Contains(output+err.Error(), secret) {
						t.Errorf("the output holds a password: %q, %v", output, err)
					}
				}

				if command == "useradd" {
					if _, err := st.Queries.GetUserByUsername(context.Background(), username); !errors.Is(err, pgx.ErrNoRows) {
						t.Errorf("a login was stored: err = %v", err)
					}
				}
				if keptHash(t) != before {
					t.Error("the password changed")
				}
			})
		}
	}
}
