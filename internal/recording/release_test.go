// SPDX-License-Identifier: Apache-2.0

package recording

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

type fakeReleaser struct {
	keys    []string
	err     error
	release func(key string) error
}

func (f *fakeReleaser) ReleaseSpoolFile(key string) error {
	f.keys = append(f.keys, key)
	if f.release != nil {
		return f.release(key)
	}
	return f.err
}

// lockedSpool is a spool holding one recording in a directory its owner
// cannot unlink in, as the switch's 0750 directories are to the application.
func lockedSpool(t *testing.T) (s *s3Storage, key, local string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root can unlink anywhere")
	}
	spool := t.TempDir()
	var err error
	s, err = newS3Storage(Config{Backend: "S3", Dir: spool, S3Endpoint: "127.0.0.1:1", S3Bucket: "bkt"})
	if err != nil {
		t.Fatal(err)
	}
	key = Key(time.Now(), uuid.Must(uuid.NewV7()).String())
	local = writeSpoolFile(t, spool, key, 100)
	dir := filepath.Dir(local)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	return s, key, local
}

func TestReleaseAsksTheSwitchWhenTheApplicationMayNotRemove(t *testing.T) {
	t.Parallel()
	s, key, _ := lockedSpool(t)
	r := &fakeReleaser{}
	s.SetSpoolReleaser(r)
	if err := s.Release(t.Context(), key); err != nil {
		t.Fatalf("release: %v", err)
	}
	if len(r.keys) != 1 || r.keys[0] != key {
		t.Errorf("the switch was asked for %v, want [%s]", r.keys, key)
	}
}

func TestReleaseNamesBothCausesWhenTheSwitchFailsToo(t *testing.T) {
	t.Parallel()
	s, key, _ := lockedSpool(t)
	s.SetSpoolReleaser(&fakeReleaser{err: errors.New("REMOVE_FAILED Permission denied")})
	err := s.Release(t.Context(), key)
	if err == nil {
		t.Fatal("a failed release reported success")
	}
	for _, want := range []string{"permission denied", "REMOVE_FAILED"} {
		if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(want)) {
			t.Errorf("the error does not carry %q: %v", want, err)
		}
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("the local cause is lost: %v", err)
	}
}

func TestReleaseWithoutAReleaserReturnsTheLocalError(t *testing.T) {
	t.Parallel()
	s, key, _ := lockedSpool(t)
	err := s.Release(t.Context(), key)
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("err = %v, want the local permission error", err)
	}
}

func TestReleaseDoesNotAskTheSwitchWhatTheApplicationRemoved(t *testing.T) {
	t.Parallel()
	spool := t.TempDir()
	s, err := newS3Storage(Config{Backend: "S3", Dir: spool, S3Endpoint: "127.0.0.1:1", S3Bucket: "bkt"})
	if err != nil {
		t.Fatal(err)
	}
	r := &fakeReleaser{err: errors.New("must not be asked")}
	s.SetSpoolReleaser(r)
	key := Key(time.Now(), uuid.Must(uuid.NewV7()).String())
	local := writeSpoolFile(t, spool, key, 100)
	if err := s.Release(t.Context(), key); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(local)); !errors.Is(err, fs.ErrNotExist) {
		t.Error("the empty dated directory was left")
	}
	// Already gone is success and short-circuits too.
	if err := s.Release(t.Context(), key); err != nil {
		t.Fatalf("release of a missing copy: %v", err)
	}
	if len(r.keys) != 0 {
		t.Errorf("the switch was asked for %v", r.keys)
	}
}

func TestAttachSpoolReleaserOnlyWhereFilesMayNeedTheSwitch(t *testing.T) {
	t.Parallel()
	withSpool, err := newS3Storage(Config{Backend: "S3", Dir: t.TempDir(), S3Endpoint: "127.0.0.1:1", S3Bucket: "bkt"})
	if err != nil {
		t.Fatal(err)
	}
	direct := &s3Storage{bucket: "bkt"}
	r := &fakeReleaser{}
	if !AttachSpoolReleaser(withSpool, r) || withSpool.releaser == nil {
		t.Error("the spool storage did not take the releaser")
	}
	if AttachSpoolReleaser(direct, r) || direct.releaser != nil {
		t.Error("S3 without a spool took a releaser")
	}
	fsStore := newFSStorage(t.TempDir())
	if !AttachSpoolReleaser(fsStore, r) || fsStore.releaser == nil {
		t.Error("the filesystem storage did not take the releaser")
	}
}

// lockedStore is a filesystem store holding one recording in a directory its
// reader cannot unlink in — the compose stack's read-only mount is one, and
// the switch's 0750 dated directories another.
func lockedStore(t *testing.T) (s *fsStorage, key, local string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root can unlink anywhere")
	}
	root := t.TempDir()
	key = Key(time.Now(), uuid.Must(uuid.NewV7()).String())
	local = writeSpoolFile(t, root, key, 100)
	dir := filepath.Dir(local)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	return newFSStorage(root), key, local
}

// Retention on the filesystem backend deletes through the switch when the
// mount refuses the application's own remove (#536).
func TestDeleteAsksTheSwitchWhenTheMountRefuses(t *testing.T) {
	t.Parallel()
	s, key, local := lockedStore(t)
	r := &fakeReleaser{release: func(string) error {
		// Play the switch: its own user can unlink in the dated directory.
		if err := os.Chmod(filepath.Dir(local), 0o755); err != nil {
			return err
		}
		return os.Remove(local)
	}}
	s.SetSpoolReleaser(r)
	if err := s.Delete(t.Context(), key); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if len(r.keys) != 1 || r.keys[0] != key {
		t.Errorf("the switch was asked for %v, want [%s]", r.keys, key)
	}
}

// A switch rooted at a different directory answers +OK for a key it never
// had. The row must stay live because the file is still visible here.
func TestDeleteFailsWhenTheSwitchSaysOKButTheFileRemains(t *testing.T) {
	t.Parallel()
	s, key, local := lockedStore(t)
	s.SetSpoolReleaser(&fakeReleaser{})
	err := s.Delete(t.Context(), key)
	if err == nil || !strings.Contains(err.Error(), "still") {
		t.Fatalf("err = %v, want the local file still present to fail the delete", err)
	}
	if _, statErr := os.Stat(local); statErr != nil {
		t.Errorf("the file was removed behind the test's back: %v", statErr)
	}
}

// A failed switch answer leaves every row due, so the next pass retries the
// whole batch; those attempts must be paced too.
func TestDeletePacesFailedSwitchAttempts(t *testing.T) {
	t.Parallel()
	// A literal floor, not a fraction of the production constant, so removing
	// the pacing makes this test fail rather than making the assertion vacuous.
	const wantPacing = 20 * time.Millisecond
	for name, r := range map[string]*fakeReleaser{
		"switch refuses":              {err: errors.New("REMOVE_FAILED Permission denied")},
		"switch says +OK, file stays": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, key, _ := lockedStore(t)
			s.SetSpoolReleaser(r)
			start := time.Now()
			if err := s.Delete(t.Context(), key); err == nil {
				t.Fatal("a failed switch attempt reported success")
			}
			if elapsed := time.Since(start); elapsed < wantPacing/2 {
				t.Errorf("failed switch attempt returned after %s, want pacing of %s", elapsed, wantPacing)
			}
		})
	}
}

func TestDeleteNamesBothCausesWhenTheSwitchFailsToo(t *testing.T) {
	t.Parallel()
	s, key, _ := lockedStore(t)
	s.SetSpoolReleaser(&fakeReleaser{err: errors.New("REMOVE_FAILED Permission denied")})
	err := s.Delete(t.Context(), key)
	if err == nil {
		t.Fatal("a failed delete reported success")
	}
	for _, want := range []string{"permission denied", "REMOVE_FAILED"} {
		if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(want)) {
			t.Errorf("the error does not carry %q: %v", want, err)
		}
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("the local cause is lost: %v", err)
	}
}

func TestDeleteWithoutAReleaserReturnsTheLocalError(t *testing.T) {
	t.Parallel()
	s, key, _ := lockedStore(t)
	err := s.Delete(t.Context(), key)
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("err = %v, want the local permission error", err)
	}
}

func TestDeleteDoesNotAskTheSwitchWhatTheApplicationRemoved(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	s := newFSStorage(root)
	r := &fakeReleaser{err: errors.New("must not be asked")}
	s.SetSpoolReleaser(r)
	key := Key(time.Now(), uuid.Must(uuid.NewV7()).String())
	local := writeSpoolFile(t, root, key, 100)
	if err := s.Delete(t.Context(), key); err != nil {
		t.Fatalf("delete: %v", err)
	}
	day := filepath.Dir(local)
	for _, dir := range []string{day, filepath.Dir(day), filepath.Dir(filepath.Dir(day))} {
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the empty dated directory %s was left", dir)
		}
	}
	if _, err := os.Stat(root); err != nil {
		t.Errorf("the empty dated directories' root was removed: %v", err)
	}
	// Already gone is success and short-circuits too.
	if err := s.Delete(t.Context(), key); err != nil {
		t.Fatalf("delete of a missing file: %v", err)
	}
	if len(r.keys) != 0 {
		t.Errorf("the switch was asked for %v", r.keys)
	}
}

// The probe file the switch writes at the spool root is not a recording key,
// so the sweep never lists it.
func TestThePendingSweepIgnoresTheSpoolProbeFile(t *testing.T) {
	t.Parallel()
	spool := t.TempDir()
	s, err := newS3Storage(Config{Backend: "S3", Dir: spool, S3Endpoint: "127.0.0.1:1", S3Bucket: "bkt"})
	if err != nil {
		t.Fatal(err)
	}
	probe := writeSpoolFile(t, spool, ".aicc-spool-probe-0123456789abcdef", 10)
	ageFile(t, probe, time.Hour)
	got, err := s.Pending(t.Context(), time.Now())
	if err != nil || len(got) != 0 {
		t.Errorf("pending = %v, %v", got, err)
	}
}
