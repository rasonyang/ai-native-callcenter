// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/rasonyang/ai-native-callcenter/internal/config"
	"github.com/rasonyang/ai-native-callcenter/internal/store"
	"github.com/rasonyang/ai-native-callcenter/internal/testdb"
)

func TestRecordingBackendRefusesFSWithAnInstanceID(t *testing.T) {
	cases := []struct {
		name    string
		cfg     config.Config
		wantErr bool
	}{
		{"id with FS", config.Config{InstanceID: "sw1", RecordingBackend: "FS"}, true},
		{"id with the default backend", config.Config{InstanceID: "sw1"}, true},
		{"id with S3", config.Config{InstanceID: "sw1", RecordingBackend: "S3"}, false},
		{"no id with FS", config.Config{RecordingBackend: "FS"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkRecordingBackend(tc.cfg)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("checkRecordingBackend = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("checkRecordingBackend accepted the file-system backend with an instance id")
			}
			for _, want := range []string{"AICC_INSTANCE_ID", "AICC_RECORDING_BACKEND"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %s", err, want)
				}
			}
		})
	}
}

func TestASchemaNewerThanTheBinaryStopsTheServerAndDoctorNamesBothVersions(t *testing.T) {
	dsn := testdb.ScratchDSN(t, "schemaahead")
	ctx := context.Background()
	st, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	if err := st.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	state, err := st.MigrationStatus(ctx)
	if err != nil {
		t.Fatalf("migration status: %v", err)
	}
	future := state.LatestVersion + 1
	if _, err := st.Pool.Exec(ctx,
		`INSERT INTO goose_db_version (version_id, is_applied) VALUES ($1, true)`, future); err != nil {
		t.Fatalf("record a future migration: %v", err)
	}

	if err := checkSchema(ctx, st); err == nil {
		t.Fatal("checkSchema accepted a schema newer than this binary")
	} else {
		for _, want := range []string{fmt.Sprint(future), fmt.Sprint(state.LatestVersion)} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("server refusal %q does not name version %s", err, want)
			}
		}
	}

	h := newHarness(t)
	h.deps.openStore = func(context.Context) (migrationReader, func(), error) {
		return fakeMigrations{state: store.MigrationState{DBVersion: future, LatestVersion: state.LatestVersion}},
			func() {}, nil
	}
	got := h.run()
	wantState(t, got, DoctorCheckSchema, DoctorStateFail)
	msg := got[DoctorCheckSchema].Message
	for _, want := range []string{fmt.Sprintf("schema %d", future), fmt.Sprintf("latest %d", state.LatestVersion)} {
		if !strings.Contains(msg, want) {
			t.Errorf("doctor schema message %q does not contain %q", msg, want)
		}
	}
}

func TestASchemaNewerThanTheBinaryInALaterSchemaStopsTheServerAndFailsDoctor(t *testing.T) {
	dsn := testdb.ScratchDSN(t, "schemaaheadlater")
	ctx := context.Background()
	installed, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer installed.Close()
	if err := installed.Migrate(ctx, nil, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	state, err := installed.MigrationStatus(ctx)
	if err != nil {
		t.Fatalf("migration status: %v", err)
	}
	future := state.LatestVersion + 1
	if _, err := installed.Pool.Exec(ctx,
		`INSERT INTO goose_db_version (version_id, is_applied) VALUES ($1, true)`, future); err != nil {
		t.Fatalf("record a future migration: %v", err)
	}
	if _, err := installed.Pool.Exec(ctx, `CREATE SCHEMA x`); err != nil {
		t.Fatalf("create schema: %v", err)
	}

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	q := u.Query()
	q.Set("search_path", "x,public")
	u.RawQuery = q.Encode()

	st, err := store.Open(ctx, u.String(), 4)
	if err != nil {
		t.Fatalf("open store with search_path: %v", err)
	}
	defer st.Close()

	if err := checkSchema(ctx, st); err == nil {
		t.Errorf("checkSchema accepted a schema newer than this binary when goose_db_version is in a later schema")
	} else {
		for _, want := range []string{fmt.Sprint(future), fmt.Sprint(state.LatestVersion)} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("server refusal %q does not name version %s", err, want)
			}
		}
	}

	h := newHarness(t)
	h.deps.openStore = func(context.Context) (migrationReader, func(), error) {
		return st, func() {}, nil
	}
	got := h.run()
	wantState(t, got, DoctorCheckSchema, DoctorStateFail)
	msg := got[DoctorCheckSchema].Message
	for _, want := range []string{fmt.Sprintf("schema %d", future), fmt.Sprintf("latest %d", state.LatestVersion)} {
		if !strings.Contains(msg, want) {
			t.Errorf("doctor schema message %q does not contain %q", msg, want)
		}
	}
}
