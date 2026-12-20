// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/rasonyang/ai-native-callcenter/internal/api"
	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
)

// maxAPIKeyNameLength matches APIKeyWrite.name maxLength in docs/openapi.json
// and the varchar(128) column width of api_keys.name.
const maxAPIKeyNameLength = 128

// runAPIKey implements `aicc apikey`, the bootstrap path for issuing the first
// API key on a headless deployment without creating a person's account or a
// browser session.
func runAPIKey(args []string) error {
	return execAPIKey(context.Background(), args, config.Load, os.Stdout, os.Stderr)
}

func execAPIKey(ctx context.Context, args []string, loadConfig func() (config.Config, error), stdout, stderr io.Writer) error {
	usage := func() {
		fmt.Fprintln(stderr, "usage: aicc apikey create -name <name> -scopes <scope,...> [-out <file>] [-json]")
	}
	if len(args) == 0 {
		usage()
		return errors.New("subcommand required (expected \"create\")")
	}
	switch args[0] {
	case "-h", "--help", "help":
		usage()
		return nil
	case "create":
		return execAPIKeyCreate(ctx, args[1:], loadConfig, stdout, stderr)
	default:
		usage()
		return fmt.Errorf("unknown apikey subcommand %q (expected \"create\")", args[0])
	}
}

func execAPIKeyCreate(ctx context.Context, args []string, loadConfig func() (config.Config, error), stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("apikey create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	nameFlag := fs.String("name", "", "what this key is for, up to 128 characters (required)")
	scopesFlag := fs.String("scopes", "", "comma-separated scopes from the API contract (required; no default)")
	outFlag := fs.String("out", "", "write only the secret to this new file (mode 0600); refused if it exists")
	asJSON := fs.Bool("json", false, "print the key as JSON (the POST /api-keys shape; without secret when -out is set)")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: aicc apikey create -name <name> -scopes <scope,...> [-out <file>] [-json]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	name, err := validateAPIKeyName(*nameFlag)
	if err != nil {
		return err
	}
	scopes, err := parseAPIKeyScopes(*scopesFlag)
	if err != nil {
		return err
	}

	outPath := *outFlag
	if outPath != "" {
		// Fail before connecting to the database when the target already exists.
		if _, err := os.Lstat(outPath); err == nil {
			return fmt.Errorf("output file %q already exists", outPath)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("check output file %q: %w", outPath, err)
		}
	}

	cfg, err := loadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	st, err := store.Open(ctx, cfg.DatabaseURL, 4)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	if err := st.Migrate(ctx, nil, nil); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	existingKeys, err := st.APIKeys().List(ctx)
	if err != nil {
		return fmt.Errorf("list api keys: %w", err)
	}
	for _, existing := range existingKeys {
		if existing.Status == store.APIKeyEnabled && existing.Name == name {
			return fmt.Errorf("an enabled API key named %q already exists (%s, prefix %s); revoke it first or choose another name",
				existing.Name, existing.ID, existing.KeyPrefix)
		}
	}

	// Create the secret file exclusively before issuing the key so a race or
	// permission failure never leaves an issued key whose secret was lost.
	var outFile *os.File
	if outPath != "" {
		f, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				return fmt.Errorf("output file %q already exists", outPath)
			}
			return fmt.Errorf("create output file %q: %w", outPath, err)
		}
		if err := f.Chmod(0o600); err != nil {
			_ = f.Close()
			_ = os.Remove(outPath)
			return fmt.Errorf("chmod output file %q: %w", outPath, err)
		}
		outFile = f
	}

	key, secret, err := st.APIKeys().Issue(ctx, name, scopes, nil)
	if err != nil {
		if outFile != nil {
			_ = outFile.Close()
			_ = os.Remove(outPath)
		}
		return fmt.Errorf("issue api key: %w", err)
	}

	if outFile != nil {
		if err := writeSecretFile(outFile, secret); err != nil {
			_ = os.Remove(outPath)
			// Revoke the key we just minted so a failed write cannot leave a
			// live credential nobody has the secret for.
			_, _ = st.APIKeys().Revoke(ctx, key.ID)
			return fmt.Errorf("write output file %q: %w", outPath, err)
		}
	}

	// Record the issuance in the audit trail. subject_kind stays NULL because
	// the schema and API contract restrict it to USER or API_KEY; the actor is
	// captured in subject_name and detail.actor so both SQL and GET /audit-logs
	// show it came from the CLI on this host. The secret never enters the row.
	actor := cliAuditActor()
	if err := st.Ledger().Audit(ctx,
		store.AuditSubject{Name: actor},
		"CLI apikey create",
		"key",
		key.ID.String(),
		map[string]any{
			"actor":     actor,
			"name":      key.Name,
			"keyPrefix": key.KeyPrefix,
			"scopes":    key.Scopes,
		},
		"",
	); err != nil {
		fmt.Fprintf(stderr, "warning: could not write audit log: %v\n", err)
	}

	return writeAPIKeyOutput(stdout, key, secret, outPath, *asJSON)
}

func validateAPIKeyName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errors.New("-name is required: a key needs a name saying what it is for")
	}
	if utf8.RuneCountInString(name) > maxAPIKeyNameLength {
		return "", fmt.Errorf("a key's name is at most %d characters", maxAPIKeyNameLength)
	}
	return name, nil
}

func parseAPIKeyScopes(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("-scopes is required (valid scopes: %s)", strings.Join(api.AllScopes, ", "))
	}
	parts := strings.Split(raw, ",")
	var scopes []string
	var unknown []string
	for _, part := range parts {
		s := strings.TrimSpace(part)
		if s == "" {
			return nil, fmt.Errorf("empty scope in -scopes (valid scopes: %s)", strings.Join(api.AllScopes, ", "))
		}
		if !api.IsScope(s) {
			unknown = append(unknown, s)
			continue
		}
		scopes = append(scopes, s)
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		unknown = slices.Compact(unknown)
		return nil, fmt.Errorf("unknown scope: %s (valid scopes: %s)",
			strings.Join(unknown, ", "), strings.Join(api.AllScopes, ", "))
	}
	slices.Sort(scopes)
	return slices.Compact(scopes), nil
}

func writeSecretFile(f *os.File, secret string) error {
	if _, err := io.WriteString(f, secret); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func cliAuditActor() string {
	host, err := os.Hostname()
	host = strings.TrimSpace(host)
	if err != nil || host == "" {
		return "cli"
	}
	return "cli@" + host
}

func writeAPIKeyOutput(w io.Writer, key store.APIKey, secret, outPath string, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if outPath != "" {
			return enc.Encode(api.APIKey{
				ID:         key.ID,
				Name:       key.Name,
				KeyPrefix:  key.KeyPrefix,
				Status:     api.APIKeyStatus(key.Status),
				Scopes:     key.Scopes,
				CreatedAt:  key.CreatedAt,
				LastUsedAt: key.LastUsedAt,
				RevokedAt:  key.RevokedAt,
			})
		}
		return enc.Encode(api.APIKeyCreated{
			ID:         key.ID,
			Name:       key.Name,
			KeyPrefix:  key.KeyPrefix,
			Status:     api.APIKeyStatus(key.Status),
			Scopes:     key.Scopes,
			CreatedAt:  key.CreatedAt,
			LastUsedAt: key.LastUsedAt,
			RevokedAt:  key.RevokedAt,
			Secret:     secret,
		})
	}

	var b strings.Builder
	fmt.Fprintf(&b, "id:     %s\n", key.ID)
	fmt.Fprintf(&b, "name:   %s\n", key.Name)
	fmt.Fprintf(&b, "prefix: %s\n", key.KeyPrefix)
	fmt.Fprintf(&b, "scopes: %s\n", strings.Join(key.Scopes, ", "))
	if outPath != "" {
		fmt.Fprintf(&b, "out:    %s\n", outPath)
	} else {
		fmt.Fprintf(&b, "secret: %s\n", secret)
	}
	_, err := io.WriteString(w, b.String())
	return err
}
