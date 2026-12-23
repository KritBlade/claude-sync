# Upgrading this fork to a new upstream release

This repository is a fork. `main` is always **the latest upstream release plus this fork's own commits on top**.
It is brought up to date only when upstream ships a release, by rebasing; never by merging. Read this before any
`git pull`, upgrade or re-clone.

- `origin`: https://github.com/KritBlade/claude-sync (this fork; push here)
- `upstream`: https://github.com/tawanorg/claude-sync (the original project; only fetch from here)

## What this fork carries

The commits above the release tag are the fork's own work. List them with:

```bash
git log --oneline $(git describe --tags --abbrev=0 main)..main
```

They cover:

- **Drive-letter case on Windows** (`internal/sync/paths.go`, `state.go`, `migrate.go`): one project folder is one
  identity whichever case its drive letter has.
- **500MB download cap and large-session warning** (`internal/storage/storage.go`, `internal/sync/sync.go`,
  `cmd/claude-sync/main.go`).
- **Windows test isolation** (`cmd/claude-sync/backup_test.go`, `internal/config/config_test.go`): tests set
  `USERPROFILE` as well as `HOME`, so they never touch the real `~/.claude`.
- **Junctions skipped when listing files** (`internal/sync/state.go`).
- **Change detection reuses recorded hashes** (`internal/sync/state.go`, `internal/sync/sync.go`): push, status,
  diff and pull read a file only when its size or modification time no longer match its record in `state.json`,
  or the record was made within two seconds of that modification time (`SyncState.CurrentHash`). A pulled file is
  recorded that way, so it is read once more; when its content still matches, its record gets `hash_verified_at`,
  which push and pull save. Push records the hash of the bytes it uploaded.
- **rebuild-history reads only new session lines** (`internal/sync/history.go`, `session_prompt_cache.go`,
  `cmd/claude-sync/main.go`): the prompts found in each session file are kept in
  `~/.claude-sync/session-prompts.json` with where they end, and a rebuild reads only lines added since. A file
  that shrank, changed at the same size or no longer matches its start and end fingerprints is read in full.
  Bump `sessionPromptRulesVersion` whenever the rules that find a prompt in a line change.
- **Conflict resolution records the cloud's version** (`internal/sync/conflict_resolution.go`,
  `cmd/claude-sync/main.go`): `claude-sync conflicts` records the resolved file under its normal state key
  (`StateKey`; on Windows it wrote a second, backslashed key) and as holding the version the conflict copy saved,
  so keeping local uploads it on the next push and keeping remote uploads nothing.
- **The ccsync wrapper** (`ccsync/`): bash and PowerShell copies, their tests, `.gitattributes`, `.npmignore`.
  It runs claude-sync, then antigravity-sync.
- **antigravity-sync** (`antigravity-sync/`): syncs Antigravity conversations through the same bucket, converting
  paths between Windows and macOS. It is its own Go module that imports claude-sync's `internal/config`,
  `internal/crypto` and `internal/storage` packages and changes no claude-sync file, so a rebase never conflicts
  with it; at worst it stops compiling when upstream changes one of those packages. See
  `antigravity-sync/README.md`.
- **Install builds kept out of `main`** (`.gitignore`): the files collected in `bin/` are published on the `builds`
  branch instead (see "Building and installing").

When upstream adopts one of these, the rebase drops this fork's copy by itself. Then remove its line here.

## Never do these

- `git pull upstream main` or `git merge upstream/...`: it merges upstream's history into `main` with a merge
  commit, and the fork stops being "release + own commits on top".
- Re-clone from upstream: the fork's commits are not there.
- `git push --force` without `--with-lease`.
- Enable GitHub Actions on the fork: `release.yml` would then run semantic-release on every push to `main`, which
  tags, commits a changelog and tries to publish to npm.

## Upgrading to a new release (e.g. v1.18.0)

Run these in the repository on one machine.

1. **Fetch the release** (downloads only, changes nothing):
   ```bash
   git fetch upstream --tags
   ```
2. **Keep a way back:**
   ```bash
   git branch backup/before-v1.18.0 main
   ```
3. **Replay the fork's commits onto the release:**
   ```bash
   git switch main
   git rebase v1.18.0
   ```
   If git stops on a conflict: fix the file, `git add <file>`, then `git rebase --continue`.
   `git rebase --abort` returns everything to how it was. Conflicts are most likely in
   `internal/sync/paths.go`, `internal/sync/state.go`, `internal/sync/sync.go` and `internal/sync/history.go`,
   where upstream's path mapping, change detection and history rebuild meet this fork's drive-letter, junction,
   recorded-hash and prompt-cache changes. Keep upstream's change and re-apply the fork's on top of it; any new
   place upstream compares a file with its record should call `SyncState.CurrentHash` rather than `HashFile`, and
   a change to how upstream finds prompts in a session line needs `sessionPromptRulesVersion` bumped.
4. **Test.** See "Testing on Windows" below. Compare against a clean run of the release tag: the same tests may
   fail on both, none may fail only on `main`. The root `go test ./...` does not include antigravity-sync, which
   is a separate module; if it no longer compiles, adapt its calls to the changed claude-sync package.
   ```bash
   go test ./...
   (cd antigravity-sync && go test ./...)
   bash ccsync/tests/run-scenarios.sh
   ```
5. **Check ccsync against the new claude-sync.** ccsync reads claude-sync's text output, and the scenario tests use
   a fake claude-sync, so they cannot catch an upstream format change. ccsync depends on:
   - `claude-sync diff`: the `Local only (N files):` header, the `  + <path> (<size>)` lines and the
     `Summary: N synced, N local only, N remote only, N modified` line (the `diff` command in
     `cmd/claude-sync/main.go`);
   - the `unknown path token` error text (`internal/sync/sync.go`);
   - the pull flags `--dry-run`, `--rebuild-history` and `-q`/`--quiet`.

   If any of these changed, update both `ccsync/ccsync` and `ccsync/ccsync.ps1`, and the fakes in
   `ccsync/tests/`. Then bump the ccsync version in both copies (the header line and `CCSYNC_VERSION` /
   `$CcsyncVersion`), e.g. to `v1.18.0-patch1`, and commit.
6. **Build, publish and install** on every machine: see "Building and installing" below.
7. **Push.** The rebase rewrote `main`, so the push has to replace it; `--force-with-lease` refuses if GitHub holds
   something this machine has not seen:
   ```bash
   git push --force-with-lease origin main
   ```
8. Once the new build has run well for a while: `git branch -D backup/before-v1.18.0`.

## Building and installing

Rebuild a tool after a change to its code, and only then: each build stamps the current commit into its version,
so a rebuilt file is always new and every machine downloads it again. antigravity-sync also compiles claude-sync's
`internal/config`, `internal/crypto` and `internal/storage`, so a change there needs it rebuilt too. Build from a
clean tree, or the version ends in `-dirty`.

1. **Build** into `bin/` (same flags as the Makefile). `.gitignore` keeps these files out of `main`.
   ```bash
   V=$(git describe --tags --always --dirty)
   GOOS=windows GOARCH=amd64 go build -ldflags "-s -w -X main.version=$V" -o bin/claude-sync-windows-amd64.exe ./cmd/claude-sync
   GOOS=darwin GOARCH=arm64 go build -ldflags "-s -w -X main.version=$V" -o bin/claude-sync-darwin-arm64 ./cmd/claude-sync
   GOOS=windows GOARCH=amd64 go -C antigravity-sync build -ldflags "-s -w -X main.version=$V" -o ../bin/antigravity-sync-windows-amd64.exe .
   GOOS=darwin GOARCH=arm64 go -C antigravity-sync build -ldflags "-s -w -X main.version=$V" -o ../bin/antigravity-sync-darwin-arm64 .
   cp ccsync/ccsync bin/ccsync-darwin
   cp ccsync/ccsync.ps1 ccsync/ccsync.cmd bin/
   ```
2. **Publish** to the `builds` branch, checked out in `../claude-sync-builds` (see "Setting up a new machine"). The
   branch holds only these seven files, in one commit that each publish replaces, so GitHub keeps only the latest
   set and `main` never holds a binary. Its `.gitattributes` stores every file byte for byte, so `ccsync-darwin`
   keeps LF line endings on Windows too.
   ```bash
   cp bin/claude-sync-* bin/antigravity-sync-* bin/ccsync* ../claude-sync-builds/
   cd ../claude-sync-builds
   git add --chmod=+x claude-sync-darwin-arm64 antigravity-sync-darwin-arm64 ccsync-darwin
   git add -A
   git commit --amend -m "builds: claude-sync <version>, antigravity-sync <version>, ccsync <version>"
   git push --force-with-lease origin builds
   cd -
   ```
3. **Fetch** on each other machine, inside `claude-sync-builds`. A publish replaces the branch's commit, which a
   `git pull` would try to merge, so reset to it instead; nothing in that folder is edited by hand:
   ```bash
   git fetch origin builds
   git reset --hard origin/builds
   ```
4. **Install** from `claude-sync-builds`. Keep each replaced file beside the new one with its version as a
   suffix, so going back is a rename.
   - Windows: `claude-sync-windows-amd64.exe` to `%USERPROFILE%\go\bin\claude-sync.exe`,
     `antigravity-sync-windows-amd64.exe` to `%USERPROFILE%\go\bin\antigravity-sync.exe`, and `ccsync.ps1` with
     `ccsync.cmd` to `%USERPROFILE%\.local\bin\`.
   - Mac: copy `claude-sync-darwin-arm64`, `antigravity-sync-darwin-arm64` and `ccsync-darwin` over the files
     `command -v claude-sync`, `command -v antigravity-sync` and `command -v ccsync` show (the first install of
     antigravity-sync goes beside claude-sync, named `antigravity-sync`). The branch records all three as
     executable.
   - Then run `ccsync pull --dry-run` once on each machine: it changes nothing, and it warns if it cannot parse
     claude-sync's output.

## On the other machine after an upgrade

A plain `git pull` there would try to merge the old `main` with the rewritten one. If that clone has no work of
its own that is not on GitHub, move it to the new `main`:

```bash
git fetch origin
git status                    # must show nothing to commit
git reset --hard origin/main
```

## Setting up a new machine

```bash
git clone https://github.com/KritBlade/claude-sync
cd claude-sync
git remote add upstream https://github.com/tawanorg/claude-sync.git
git fetch upstream --tags
git worktree add ../claude-sync-builds builds
```

A machine that only installs builds can clone just the `builds` branch instead; steps 3 and 4 of "Building and
installing" then run in that clone:

```bash
git clone --single-branch --branch builds https://github.com/KritBlade/claude-sync claude-sync-builds
```

## Testing on Windows

- Tests that open sockets (`cmd/claude-sync`, `internal/storage/webdav`) are blocked by the firewall when run with
  plain `go test`, because each run builds the test program under a new random path. Build them to fixed paths
  that are allowed in the firewall, and run each from its package folder:
  ```bash
  go test -c -o bin/tests/webdav.test.exe ./internal/storage/webdav/
  go test -c -o bin/tests/claude-sync-cmd.test.exe ./cmd/claude-sync/
  (cd internal/storage/webdav && ../../../bin/tests/webdav.test.exe)
  (cd cmd/claude-sync && ../../bin/tests/claude-sync-cmd.test.exe)
  ```
  Run every other package with `go test`. antigravity-sync's tests open no sockets.
- Four tests expect Unix file modes and fail on Windows, upstream's tree included:
  `TestCreateBackupSetsRestrictivePermissions`, `TestSaveFilePermissions`, `TestCrossDeviceSessionSync` and
  `TestPullSetsRestrictivePermissions`.
- On a PC whose antivirus scans files as they are written, a few runs in a hundred fail with
  `TempDir RemoveAll cleanup: ... The directory is not empty`: the test's checks passed, and deleting its
  temporary folder failed while the scanner still held a file. Rerun the test; only a failure of its own checks
  counts. Upstream's tree fails the same way.
- `gofmt -l .` lists every file because the checkout has CRLF line endings. Check the committed content instead:
  `git show HEAD:<file> | gofmt -l`.

## Sending fixes upstream

Every fork commit upstream merges is one fewer to carry through each rebase. The junction fix, the Windows test
isolation and the recorded-hash change detection fix general problems and are the best candidates for a pull
request to `tawanorg/claude-sync`.
