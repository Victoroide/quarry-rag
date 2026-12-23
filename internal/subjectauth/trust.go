package subjectauth

import (
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Victoroide/quarry-rag/internal/credential"
	jose "github.com/go-jose/go-jose/v4"
)

const (
	maxTrustBytes = 64 << 10
	maxTrustKeys  = 16

	// trustLogInterval is the least time between two log lines about the state of
	// one trust file.
	trustLogInterval = time.Minute
)

// trustCheck names the check that a trust file failed. It is empty when the file
// passed them all, and it never holds a value from the file.
type trustCheck string

const (
	checkFileMissing     trustCheck = "file_missing"
	checkFileUnreadable  trustCheck = "file_unreadable"
	checkFileType        trustCheck = "file_type"
	checkFilePermissions trustCheck = "file_permissions"
	checkFileSize        trustCheck = "file_size"
	checkFormat          trustCheck = "format"
	checkExpiresAt       trustCheck = "expires_at"
	checkKeys            trustCheck = "keys"
	checkExpired         trustCheck = "expired"
	checkAuditRecord     trustCheck = "audit_record"
)

type trustSnapshot struct {
	digest    [sha256.Size]byte
	expiresAt time.Time
	keys      map[string]*rsa.PublicKey
	failed    trustCheck
}

// TrustEvent describes a trust-file load, key rotation, or availability failure
// without exposing key material or file paths.
type TrustEvent struct {
	Action  string
	Outcome string
	Reason  string
}

// TrustObserver records trust-file transitions. Returning an error on a key
// load or rotation rejects the transition so unaudited keys cannot be used.
type TrustObserver func(TrustEvent) error

type trustFile struct {
	path                 string
	observer             TrustObserver
	readFile             func(string, int64, fs.FileMode) ([]byte, error)
	mu                   sync.Mutex
	last                 trustSnapshot
	unavailable          bool
	transitionInProgress bool
	generation           uint64
	// logged is the state of the last log line, or of the first load.
	logged   trustCheck
	loggedAt time.Time
}

func (f *trustFile) load(now func() time.Time) (trustSnapshot, error) {
	f.mu.Lock()
	if f.transitionInProgress {
		f.mu.Unlock()
		return trustSnapshot{}, errTrustChanging
	}
	generation := f.generation
	f.mu.Unlock()

	_, digest, err := f.readTrustBytes()

	f.mu.Lock()
	// A completed transition also invalidates samples taken before it began.
	if f.transitionInProgress || generation != f.generation {
		f.mu.Unlock()
		return trustSnapshot{}, errTrustChanging
	}
	if err != nil {
		return f.failUnavailableLocked(now, trustSnapshot{failed: readCheck(err)})
	}
	last := f.last
	if last.keys != nil && digest == last.digest {
		if !now().Before(last.expiresAt) {
			return f.failUnavailableLocked(now, last.refusedBy(checkExpired))
		}
		f.unavailable = false
		report := f.stateChangeLocked(now, last)
		f.mu.Unlock()
		report()
		return last, nil
	}

	f.reserveTransitionLocked()
	f.mu.Unlock()
	return f.loadTransition(now, last)
}

// loadTransition owns the reservation through both rereads and the audit.
func (f *trustFile) loadTransition(now func() time.Time, last trustSnapshot) (trustSnapshot, error) {
	defer f.releaseTransition()

	candidate, ok := f.freshTrust(now, last)
	if !ok {
		f.mu.Lock()
		return f.failUnavailableLocked(now, candidate)
	}
	if last.keys != nil && candidate.digest == last.digest {
		return f.publishFresh(now, last)
	}

	reason := "trust_loaded"
	if last.keys != nil {
		reason = "trust_rotated"
	}
	if f.observer != nil {
		if err := f.observer(TrustEvent{Action: "trust_key_load", Outcome: "allow", Reason: reason}); err != nil {
			f.mu.Lock()
			report := f.stateChangeLocked(now, candidate.refusedBy(checkAuditRecord))
			f.mu.Unlock()
			report()
			return trustSnapshot{}, ErrAuthorityUnavailable
		}
	}

	current, ok := f.freshTrust(now, candidate)
	if !ok {
		f.mu.Lock()
		return f.failUnavailableLocked(now, current)
	}
	if current.digest != candidate.digest {
		return trustSnapshot{}, errTrustChanging
	}
	return f.publishFresh(now, current)
}

func (f *trustFile) publishFresh(now func() time.Time, snapshot trustSnapshot) (trustSnapshot, error) {
	f.mu.Lock()
	if !now().Before(snapshot.expiresAt) {
		return f.failUnavailableLocked(now, snapshot.refusedBy(checkExpired))
	}
	f.last = snapshot
	f.unavailable = false
	report := f.stateChangeLocked(now, snapshot)
	f.mu.Unlock()
	report()
	return snapshot, nil
}

// readTrustBytes checks the file policy on every read, including cache hits.
func (f *trustFile) readTrustBytes() (data []byte, digest [sha256.Size]byte, err error) {
	readFile := f.readFile
	if readFile == nil {
		readFile = credential.ReadFile
	}
	data, err = readFile(f.path, maxTrustBytes, 0o022)
	if err != nil {
		return nil, digest, err
	}
	return data, sha256.Sum256(data), nil
}

// freshTrust reads the file again. A snapshot that is not usable names the check
// that failed.
func (f *trustFile) freshTrust(now func() time.Time, cached trustSnapshot) (trustSnapshot, bool) {
	data, digest, err := f.readTrustBytes()
	if err != nil {
		return trustSnapshot{failed: readCheck(err)}, false
	}
	snapshot := cached
	if cached.keys == nil || cached.digest != digest {
		parsed, ok := parseTrust(data)
		if !ok {
			return parsed, false
		}
		parsed.digest = digest
		snapshot = parsed
	}
	if !now().Before(snapshot.expiresAt) {
		return snapshot.refusedBy(checkExpired), false
	}
	return snapshot, true
}

func (s trustSnapshot) refusedBy(check trustCheck) trustSnapshot {
	s.failed = check
	return s
}

func readCheck(err error) trustCheck {
	switch {
	case errors.Is(err, credential.ErrFileMissing):
		return checkFileMissing
	case errors.Is(err, credential.ErrFileType):
		return checkFileType
	case errors.Is(err, credential.ErrFilePermissions):
		return checkFilePermissions
	case errors.Is(err, credential.ErrFileSize):
		return checkFileSize
	default:
		return checkFileUnreadable
	}
}

// stateChangeLocked returns the function that logs the state of the file, to be
// called without mu. It logs nothing while the state is the one of the last line,
// before the file was good once, and within trustLogInterval of the last line. A
// change within that time is logged by the first check after it, if it lasts.
func (f *trustFile) stateChangeLocked(now func() time.Time, snapshot trustSnapshot) func() {
	check := snapshot.failed
	if check == f.logged || f.last.keys == nil {
		return func() {}
	}
	at := now()
	if !f.loggedAt.IsZero() && at.Sub(f.loggedAt) < trustLogInterval {
		return func() {}
	}
	f.logged, f.loggedAt = check, at
	return func() {
		switch check {
		case "":
			slog.Info("trust file accepted again", "path", f.path)
		case checkExpired:
			slog.Error("trust file refused", "path", f.path, "check", string(check), "expires_at", snapshot.expiresAt)
		default:
			slog.Error("trust file refused", "path", f.path, "check", string(check))
		}
	}
}

// failUnavailableLocked releases mu and records one best-effort event per
// episode. A transition caller already owns the reservation.
func (f *trustFile) failUnavailableLocked(now func() time.Time, refused trustSnapshot) (trustSnapshot, error) {
	notify := !f.unavailable && f.observer != nil
	f.unavailable = true
	if notify && !f.transitionInProgress {
		f.reserveTransitionLocked()
		defer f.releaseTransition()
	}
	report := f.stateChangeLocked(now, refused)
	f.mu.Unlock()
	report()
	if notify {
		_ = f.observer(TrustEvent{Action: "trust_key_load", Outcome: "error", Reason: "trust_unavailable"})
	}
	return trustSnapshot{}, ErrAuthorityUnavailable
}

func (f *trustFile) reserveTransitionLocked() {
	f.transitionInProgress = true
	f.generation++
}

func (f *trustFile) releaseTransition() {
	f.mu.Lock()
	f.transitionInProgress = false
	f.mu.Unlock()
}

func parseTrust(raw []byte) (trustSnapshot, bool) {
	refused := func(check trustCheck) (trustSnapshot, bool) { return trustSnapshot{failed: check}, false }
	var document map[string]jsontext.Value
	if err := credential.DecodeObject(raw, &document); err != nil {
		return refused(checkFormat)
	}
	for name := range document {
		switch lower := strings.ToLower(name); lower {
		case "keys", "expires_at":
			if name != lower {
				return refused(checkFormat)
			}
		}
	}
	var expiresAt time.Time
	if json.Unmarshal(document["expires_at"], &expiresAt) != nil || expiresAt.IsZero() {
		return refused(checkExpiresAt)
	}
	var entries []jsontext.Value
	if document["keys"].Kind() != '[' || json.Unmarshal(document["keys"], &entries) != nil || len(entries) > maxTrustKeys {
		return refused(checkKeys)
	}
	keys := make(map[string]*rsa.PublicKey, len(entries))
	for _, entry := range entries {
		kid, key := parseTrustKey(entry)
		if key == nil || keys[kid] != nil {
			return refused(checkKeys)
		}
		keys[kid] = key
	}
	return trustSnapshot{expiresAt: expiresAt, keys: keys}, true
}

func parseTrustKey(raw jsontext.Value) (string, *rsa.PublicKey) {
	var fields map[string]jsontext.Value
	if raw.Kind() != '{' || json.Unmarshal(raw, &fields) != nil {
		return "", nil
	}
	for name, value := range fields {
		switch name {
		case "kid", "kty", "n", "e":
		case "use":
			if stringValue(value) != "sig" {
				return "", nil
			}
		case "alg":
			if stringValue(value) != string(jose.RS256) {
				return "", nil
			}
		case "key_ops":
			var methods []string
			if json.Unmarshal(value, &methods) != nil || len(methods) != 1 || methods[0] != "verify" {
				return "", nil
			}
		default:
			return "", nil
		}
	}
	kid := stringValue(fields["kid"])
	if kid == "" || stringValue(fields["kty"]) != "RSA" || !base64UInt(fields["n"]) || !base64UInt(fields["e"]) {
		return "", nil
	}
	var jwk jose.JSONWebKey
	if err := jwk.UnmarshalJSON(raw); err != nil {
		return "", nil
	}
	key, ok := jwk.Key.(*rsa.PublicKey)
	if !ok || key.N.BitLen() < 2048 || key.N.Bit(0) != 1 || key.E < 3 || int64(key.E) >= 1<<31 || key.E%2 != 1 {
		return "", nil
	}
	return kid, key
}

func base64UInt(raw jsontext.Value) bool {
	value := stringValue(raw)
	data, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil && len(data) > 0 && data[0] != 0 && !strings.ContainsAny(value, "\r\n")
}
