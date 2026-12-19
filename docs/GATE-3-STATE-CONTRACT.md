# Local state and operation journal contract

Automated phase. Own `internal/state` (plus module metadata for SQLite). Use SQLite (a pinned maintained Go driver, e.g. mattn/go-sqlite3 for Apple Silicon target). No system-wide dependency installation. External native mutations must use the per-scope lock. All tests use temp directories, fake package state and fixed time.

```go
type Scope struct { Backend model.Backend; Prefix string }
type Claim struct { ID model.ID; Expires time.Time }
type Lease struct { Token string; IDs []model.ID; PID int; ProcessStart string; Started time.Time }
type Project struct { Path string; Roots []model.ID }
type Data struct { Managed []model.ID; Exempt []model.ID; Claims []Claim; Leases []Lease; Projects []Project }
type Operation struct { ID string; Kind string; Status string; Before, After []byte; Message string; Started time.Time }
```

`Open(path string) (*Store,error)` creates private state file/directory, sets journal/busy behavior, schema migrations and verifies schema version. `Close() error`; `Load(ctx,scope) (Data,error)` returns empty data if no row. `Update(ctx,scope, func(*Data)error) error` atomically reads/modifies/writes state in transaction. `Record(ctx,scope,op Operation) error` inserts/update operation (durable intermediate snapshots); `History(ctx,scope) ([]Operation,error)` ordered recent operations. Store scope includes backend+prefix. Handle corrupted/malformed data as errors, not empty. Keep authorization/provenance explicit. SQLite JSON payload for Data is fine with versioned schema and transactions. Use restrictive perms (0700 dirs/0600 DB) where practical, validate absolute path. Never silently clear state or lose operations. 

`Acquire(ctx,path) (*Lock,error)` stable OS file lock with exclusive nonblocking retry and context cancellation. `(*Lock).Close() error` release. Never delete lock file during unlock. Lock path is a stable per-scope file derived by caller; prevent lock symlink traversal where practical. `Scope.Key() string` deterministic collision-safe stable identifier, suitable for lock filename. Tests confirm same scope exclusion, separate scope independence, cancellation, state isolation, rollback on callback failure, history updates and reopening. User requested no human review gates; local independent review still applies.
