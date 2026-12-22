package releasestore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"time"

	"frmnt/internal/execenv"
	"frmnt/internal/githubrelease"
)

// Lease permanently reserves an immutable generation until execution is known
// complete or the user explicitly releases it. The reservation is written
// before launching, so a launcher crash cannot authorize collection.
type Lease struct {
	Schema       int                    `json:"schema"`
	Token        string                 `json:"token"`
	Release      githubrelease.Resolved `json:"release"`
	PID          int                    `json:"pid"`
	ProcessStart string                 `json:"process_start"`
	Started      time.Time              `json:"started"`
}

func validToken(token string) bool {
	if len(token) != 32 {
		return false
	}
	b, err := hex.DecodeString(token)
	return err == nil && hex.EncodeToString(b) == token
}

func (s Store) leasePath(token string) string { return filepath.Join(s.leasesDir(), token+".json") }

// processRunning treats uncertain observations as running. It does not release
// leases on its own, even for positively absent launcher processes.
func processRunning(ctx context.Context, l Lease) (bool, error) {
	start, err := processStart(ctx, l.PID)
	if err == nil {
		return start == l.ProcessStart, nil
	}
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if errors.Is(syscall.Kill(l.PID, 0), syscall.ESRCH) {
		return false, nil
	}
	return true, fmt.Errorf("cannot establish process %d identity", l.PID)
}

func (s Store) listLeases() ([]Lease, error) {
	entries, err := os.ReadDir(s.leasesDir())
	if err != nil {
		return nil, err
	}
	leases := make([]Lease, 0, len(entries))
	for _, entry := range entries {
		if temporaryName(entry.Name(), ".metadata-") {
			if err := checkAbandonedFile(filepath.Join(s.leasesDir(), entry.Name()), maxReceiptBytes); err != nil {
				return nil, err
			}
			continue
		}
		token, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !validToken(token) {
			return nil, errors.New("unrecognized release lease metadata")
		}
		var l Lease
		if err := readMetadata(s.leasePath(token), &l); err != nil {
			return nil, err
		}
		if l.Schema != activationSchema || l.Token != token || l.PID <= 0 || l.ProcessStart == "" || l.Started.IsZero() || l.Release.Validate() != nil {
			return nil, errors.New("invalid release lease metadata")
		}
		leases = append(leases, l)
	}
	return leases, nil
}

// Leases is a read-only snapshot of all release reservations. A dead process
// still has a retained reservation until explicitly released by the user.
func (s Store) Leases(ctx context.Context) ([]Lease, error) {
	ready, err := s.Inspect()
	if err != nil || !ready {
		return nil, err
	}
	lock, err := s.readLock(ctx)
	if err != nil {
		return nil, err
	}
	if lock != nil {
		defer lock.Close()
	}
	return s.listLeases()
}

func (s Store) reserve(ctx context.Context, r githubrelease.Resolved) (Lease, error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, err
	}
	start, err := processStart(ctx, os.Getpid())
	if err != nil {
		return Lease{}, fmt.Errorf("unable to identify launcher process: %w", err)
	}
	var b [16]byte
	if _, err = rand.Read(b[:]); err != nil {
		return Lease{}, err
	}
	l := Lease{Schema: activationSchema, Token: hex.EncodeToString(b[:]), Release: r, PID: os.Getpid(), ProcessStart: start, Started: time.Now().UTC()}
	if err = publishMetadata(s.leasePath(l.Token), l, false); err != nil {
		return Lease{}, err
	}
	return l, nil
}

func (s Store) removeLease(l Lease) error {
	var actual Lease
	if err := readMetadata(s.leasePath(l.Token), &actual); err != nil {
		return err
	}
	if !reflect.DeepEqual(actual, l) {
		return errors.New("release lease changed")
	}
	if err := os.Remove(s.leasePath(l.Token)); err != nil {
		return err
	}
	return syncDir(s.leasesDir())
}

func (s Store) releaseFinished(l Lease) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lock, err := s.lockRecovery(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	return s.removeLease(l)
}

// ReleaseLease is the explicit acknowledgement that no descendant still uses
// a retained generation. Never release a positively live or uncertain owner.
func (s Store) ReleaseLease(ctx context.Context, token string) error {
	if !validToken(token) {
		return errors.New("invalid release lease token")
	}
	ready, err := s.Inspect()
	if err != nil {
		return err
	}
	if !ready {
		return errors.New("release store is not initialized")
	}
	lock, err := s.lockRecovery(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	leases, err := s.listLeases()
	if err != nil {
		return err
	}
	for _, l := range leases {
		if l.Token != token {
			continue
		}
		running, err := processRunning(ctx, l)
		if err != nil || running {
			return errors.Join(errors.New("release lease owner may still be running"), err)
		}
		return s.removeLease(l)
	}
	return errors.New("unknown release lease")
}

// Executable returns a receipt-verified absolute export path from an immutable
// generation. The callers launching it must reserve a lease under the store lock.
func (s Store) Executable(r githubrelease.Resolved, command string) (string, error) {
	name, ok := r.Bins[command]
	if !ok {
		return "", fmt.Errorf("release %s does not export %q", r.Repo, command)
	}
	if _, err := s.Verify(r); err != nil {
		return "", err
	}
	return filepath.Join(s.generation(r), "payload", filepath.FromSlash(name)), nil
}

func (s Store) commandPath(r githubrelease.Resolved) string {
	names := make([]string, 0, len(r.Bins))
	for command := range r.Bins {
		names = append(names, command)
	}
	sort.Strings(names)
	dirs := []string{}
	seen := map[string]bool{}
	for _, name := range names {
		dir := filepath.Dir(filepath.Join(s.generation(r), "payload", filepath.FromSlash(r.Bins[name])))
		if !seen[dir] {
			dirs = append(dirs, dir)
			seen[dir] = true
		}
	}
	dirs = append(dirs, s.BinPath())
	if ambient := os.Getenv("PATH"); ambient != "" {
		dirs = append(dirs, ambient)
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

// Run launches an explicitly selected, verified generation. It is intended
// for project and one-off commands and does not change the global activation.
func (s Store) Run(ctx context.Context, r githubrelease.Resolved, command string, args []string, in io.Reader, out, errOut io.Writer) (int, error) {
	ready, err := s.Inspect()
	if err != nil {
		return 1, err
	}
	if !ready {
		return 1, errors.New("release store is not initialized")
	}
	if r.IsSelf() {
		return 1, errors.New("self cannot be executed as a disposable package")
	}
	lock, err := s.lock(ctx)
	if err != nil {
		return 1, err
	}
	return s.runLocked(ctx, lock, r, command, args, in, out, errOut)
}

// RunLauncher selects the active package for a stable public command. The
// private launcher does no configuration parsing, network or package mutation.
func RunLauncher(ctx context.Context, root, command string, args []string, in io.Reader, out, errOut io.Writer) (int, error) {
	s := Store{Root: root}
	ready, err := s.Inspect()
	if err != nil {
		return 1, err
	}
	if !ready {
		return 1, errors.New("release store is not initialized")
	}
	lock, err := s.lockRecovery(ctx)
	if err != nil {
		return 1, err
	}
	index, _, err := s.loadIndex()
	if err != nil {
		lock.Close()
		return 1, err
	}
	if err = s.checkActiveRemovalTargets(index); err != nil {
		lock.Close()
		return 1, err
	}
	r, ok := indexExports(index)[command]
	if !ok {
		lock.Close()
		return 127, fmt.Errorf("release command %q has no active package", command)
	}
	if err = s.verifyLauncher(); err != nil {
		lock.Close()
		return 1, err
	}
	if owned, err := s.linkOwned(command); err != nil || !owned {
		lock.Close()
		return 1, errors.Join(errors.New("release launcher link is not active"), err)
	}
	return s.runLocked(ctx, lock, r, command, args, in, out, errOut)
}

func (s Store) runLocked(ctx context.Context, lock io.Closer, r githubrelease.Resolved, command string, args []string, in io.Reader, out, errOut io.Writer) (int, error) {
	executable, err := s.Executable(r, command)
	if err != nil {
		lock.Close()
		return 1, err
	}
	l, err := s.reserve(ctx, r)
	if err != nil {
		lock.Close()
		return 1, err
	}
	if err = lock.Close(); err != nil {
		return 1, err
	}
	path := s.commandPath(r)
	if r.IsSelf() { // Self callers need stable public command paths and separate package leases.
		path = s.BinPath()
		if ambient := os.Getenv("PATH"); ambient != "" {
			path += string(os.PathListSeparator) + ambient
		}
	}
	code, uncertain, runErr := execenv.RunTracked(ctx, executable, path, args, in, out, errOut)
	// For frmnt itself the direct management process is the protected object.
	// Any independently running release tooling uses its own reservation.
	if !uncertain || r.IsSelf() && runErr == nil {
		if err := s.releaseFinished(l); err != nil {
			return code, errors.Join(runErr, fmt.Errorf("release lease %s retained: %w", l.Token, err))
		}
	} else if errOut != nil {
		_, _ = fmt.Fprintf(errOut, "frmnt retained release lease %s for %s; release it when no process still uses this generation\n", l.Token, r.Repo)
	}
	return code, runErr
}

func (s Store) checkSelfDeactivation(ctx context.Context, _ githubrelease.Resolved) error {
	leases, err := s.listLeases()
	if err != nil {
		return err
	}
	for _, l := range leases {
		if !l.Release.IsSelf() {
			continue
		}
		if l.PID == os.Getppid() {
			// An invocation running via its verified launcher may remove its own
			// active export. Its payload remains protected by the lease and by
			// the permanent self retention rule. PID alone is insufficient.
			started, err := processStart(ctx, l.PID)
			if err == nil && started == l.ProcessStart {
				executable, eErr := os.Executable()
				payload, pErr := s.Executable(l.Release, "frmnt")
				if eErr == nil && pErr == nil {
					a, aErr := os.Stat(executable)
					b, bErr := os.Stat(payload)
					if aErr == nil && bErr == nil && os.SameFile(a, b) {
						continue
					}
				}
			}
		}
		return fmt.Errorf("self removal blocked by release lease %s", l.Token)
	}
	return nil
}

// ReserveSession protects every verified release generation for the duration of
// a project shell or command. No external process starts until all leases are
// durably reserved. Call FinishSession with its tracked completion result.
func (s Store) ReserveSession(ctx context.Context, releases []githubrelease.Resolved) ([]string, error) {
	if len(releases) == 0 {
		return nil, nil
	}
	ready, err := s.Inspect()
	if err != nil {
		return nil, err
	}
	if !ready {
		return nil, errors.New("release store not initialized")
	}
	lock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	for _, r := range releases {
		if r.IsSelf() {
			return nil, errors.New("self cannot be included in a project release session")
		}
		if _, err = s.Verify(r); err != nil {
			return nil, err
		}
	}
	leases := []Lease{}
	seen := map[string]bool{}
	for _, r := range releases {
		generation := generationKey(r)
		if seen[generation] {
			continue
		}
		seen[generation] = true
		l, err := s.reserve(ctx, r)
		if err != nil {
			for _, reserved := range leases {
				err = errors.Join(err, s.removeLease(reserved))
			}
			return nil, err
		}
		leases = append(leases, l)
	}
	tokens := make([]string, 0, len(leases))
	for _, l := range leases {
		tokens = append(tokens, l.Token)
	}
	return tokens, nil
}

// FinishSession retains all tokens on uncertain completion. Otherwise it
// removes only reservations owned by this exact process and start identity.
func (s Store) FinishSession(ctx context.Context, tokens []string, uncertain bool) error {
	if uncertain || len(tokens) == 0 {
		return nil
	}
	lock, err := s.lockRecovery(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	start, err := processStart(ctx, os.Getpid())
	if err != nil {
		return err
	}
	leases := []Lease{}
	seen := map[string]bool{}
	for _, token := range tokens {
		if !validToken(token) || seen[token] {
			return errors.New("invalid project session lease token")
		}
		seen[token] = true
		var l Lease
		if err = readMetadata(s.leasePath(token), &l); err != nil {
			return err
		}
		if l.Schema != activationSchema || l.Token != token || l.PID != os.Getpid() || l.ProcessStart != start {
			return errors.New("project session lease belongs to another process")
		}
		leases = append(leases, l)
	}
	for _, l := range leases {
		if err = s.removeLease(l); err != nil {
			return err
		}
	}
	return nil
}
