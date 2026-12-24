// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/rasonyang/ai-native-callcenter/internal/auth"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// runUserAdd implements `aicc useradd`, the bootstrap path for the first
// administrator. It applies migrations first so it works on an empty database.
func runUserAdd(args []string) error {
	fs := flag.NewFlagSet("useradd", flag.ExitOnError)
	username := fs.String("username", "", "login name (required)")
	password := fs.String("password", "", "password, at least 8 characters (this or -password-stdin)")
	isPasswordStdin := fs.Bool("password-stdin", false, "read the password from standard input")
	display := fs.String("display-name", "", "display name (defaults to the username)")
	role := fs.String("role", string(auth.RoleAdmin), "AGENT, SUPERVISOR or ADMIN")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := refuseArguments(fs); err != nil {
		return err
	}
	if *isPasswordStdin {
		var err error
		if *password, err = passwordFromStdin(fs); err != nil {
			return err
		}
	}
	if *username == "" || *password == "" {
		fs.Usage()
		return errors.New("username and password are required")
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	ctx := context.Background()
	st, err := store.Open(ctx, cfg.DatabaseURL, 2)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	if err := st.Migrate(ctx, nil, nil); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	svc := auth.NewService(st.Queries, cfg.SessionTTL)
	id, err := svc.CreateUser(ctx, auth.NewUser{
		Username:    *username,
		Password:    *password,
		DisplayName: *display,
		Role:        auth.Role(*role),
	})
	if err != nil {
		return err
	}

	fmt.Fprintf(os.Stdout, "created user %s (%s) with role %s\n", id.Username, id.UserID, id.Role)
	return nil
}

// refuseArguments refuses an argument that belongs to no flag. Parsing stops at
// it, so a -role after it would be ignored and the login made an ADMIN. The
// error does not repeat the argument: it may be part of a password.
func refuseArguments(fs *flag.FlagSet) error {
	if fs.NArg() > 0 {
		return errors.New("unexpected argument that belongs to no flag; quote a value that holds spaces, and give -password-stdin no value")
	}
	return nil
}

// passwordFromStdin reads the password -password-stdin asks for: all of
// standard input less one trailing line ending. -password may not be given
// beside it, even as an empty string.
func passwordFromStdin(fs *flag.FlagSet) (string, error) {
	isPasswordGiven := false
	fs.Visit(func(f *flag.Flag) { isPasswordGiven = isPasswordGiven || f.Name == "password" })
	if isPasswordGiven {
		return "", errors.New("give -password or -password-stdin, not both")
	}
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		return "", fmt.Errorf("read the password from standard input: %w", err)
	}
	password := string(input)
	if line, ok := strings.CutSuffix(password, "\n"); ok {
		password = strings.TrimSuffix(line, "\r")
	}
	return password, nil
}
