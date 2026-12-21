# subgit

`subgit` exposes a directory inside a public GitHub repository as a normal Git repository. It materializes filtered Git history, so ordinary Git clients see the selected directory as their checkout root. The URL contains one identifier: `OWNER/REPOSITORY/FOLDER`.

## Hosted service

The reference deployment is available at **https://subgit.gakoy.com**. Clone a directory directly by replacing `OWNER/REPOSITORY/FOLDER`:

```sh
git clone https://subgit.gakoy.com/labri-progress/what-are-they-doing/paper.git
git clone https://subgit.gakoy.com/monperrus/test-repo-public/.github.git
```

For an OAuth-authorized write-through push, visit:

```text
https://subgit.gakoy.com/auth/github?return_to=/OWNER/REPOSITORY/FOLDER.git
```

Then copy the push-URL command from the callback page, commit as usual, and run `git push`. That password expires after eight hours.

Without a browser, push with a GitHub token as the HTTPS password (any user name). With the GitHub CLI, configure a credential helper once:

```sh
git config --global credential.https://subgit.gakoy.com.helper \
  '!f() { test "$1" = get && echo username=x-access-token && echo "password=$(gh auth token)"; }; f'
```

The push is applied to GitHub with that token, so it needs write access to the upstream repository.

Requested GitHub directories are cached. Their virtual history contains commits that affect the selected path, with that path removed from the checkout root. All directories of one upstream share a blobless mirror (commits and trees only); a build downloads only the file contents under its directory, so a new directory of a large repository is ready in seconds.

## Traceability

Virtual commits have different ids from their upstream commits, because the selected path is removed. Each virtual commit names its upstream commit:

- in an `Upstream-Commit: <sha>` trailer of its message;
- in a note under `refs/notes/upstream`. Git does not fetch notes by default. Every rebuild replaces this ref (it is not a fast-forward), so fetch it with a forced refspec; to get it with every fetch, configure it once with `git config --add remote.origin.fetch '+refs/notes/upstream:refs/notes/upstream'`. Then `git log --notes=upstream` shows them.

A commit pushed through subgit has no `Upstream-Commit` trailer, since its id is chosen by the pusher before the upstream commit exists. Instead, its upstream commit carries everything needed to rebuild the pushed commit, byte for byte, from upstream alone:

```
update paper.tex

Subgit-Metadata-Version: 1
Subgit-Mount-Path: paper
Subgit-Repository: https://subgit.gakoy.com/labri-progress/what-are-they-doing/paper.git
Subgit-Commit: 0f69682de392fdab3e21774d347d51dab5323221
Subgit-Server: https://github.com/monperrus/subgit/commit/f1418d3...
Subgit-Header: gpgsig LS0tLS1CRUdJTiBQR1Ag...
```

- `Subgit-Metadata-Version`: the version of this encoding.
- `Subgit-Mount-Path`: the upstream directory that is the root of the virtual repository.
- `Subgit-Repository`: the clone URL of the virtual repository, where `Subgit-Commit` can be fetched. Informative, absent when the service's public URL (`SUBGIT_PUBLIC_URL`) is not set.
- `Subgit-Commit`: the id of the pushed commit.
- `Subgit-Server`: the subgit source at the commit the server ran when it wrote this commit (Dokku's `GIT_REV`, else the commit `go build` recorded; the bare repository URL when neither is known). It is informative: the rebuild only removes it.
- `Subgit-Header`: one per header of the pushed commit other than tree, parent, author and committer (a GPG/SSH signature, an encoding), in order: its name and its base64 value.
- `Subgit-Message`: present only when removing these trailers does not give back the pushed message exactly (no final newline, extra blank lines, its own `Subgit-*` trailers): the base64 message.

The pushed commit is: the upstream tree at the mount path; the parents as rebuilt; the upstream `author` and `committer` lines, which are those of the pushed commit, followed by the `Subgit-Header` headers; and the upstream message without these trailers (and without the blank line before them, if they form their own paragraph) ending with one newline, or else the `Subgit-Message` value. A rebuild keeps it only if its id equals `Subgit-Commit`, otherwise it gives the commit an `Upstream-Commit` trailer like any other. A pushed merge never matches, since its side parents are not projected upstream. The note names the upstream commit as for any other commit.

Commits pushed before metadata version 1 carry only `Subgit-Commit`; subgit rebuilds them from the copies it stored when they were pushed.

## Freshness guarantee

subgit never advertises stale refs. Every clone, fetch and push starts with a ref advertisement (`info/refs`). At that point subgit runs `git ls-remote` against GitHub and compares the upstream head with the commit the cache was built from. That commit is recorded in `subgit-upstream` inside each virtual repository, together with the build format of the subgit version that built it.

- Heads match: the cache is served. This adds one `ls-remote` round trip, about 0.5 s.
- Upstream moved: the request waits up to `refresh_wait` for the rebuild. If the rebuild takes longer, the request fails with `503 Service Unavailable`, `Retry-After: 10` and the message `upstream moved; the virtual repository is being rebuilt, retry shortly`. Rerun the Git command.
- GitHub unreachable: the request fails with `503` and the message `cannot verify freshness against upstream`. subgit does not fall back to the cache.

Freshness does not depend on time or on process state. A restart, a failed earlier refresh, or a cache built by a subgit version with another build format all trigger a rebuild on the next request. A background poller rebuilds known repositories every `refresh_interval`, so the rebuild usually happens before anyone fetches.

## Local run

```sh
mkdir -p data
cp config.example.json data/config.json
SUBGIT_CONFIG=$PWD/data/config.json SUBGIT_DATA_DIR=$PWD/data go run .
git clone http://localhost:8080/monperrus/test-repo-public/.github.git
```

Configuration keys (all optional):

- `listen` (default `:8080`)
- `data_dir` (default `/data`; overridden by `SUBGIT_DATA_DIR`)
- `refresh_interval` (default `1m`): background poll period. It only affects latency, never correctness.
- `refresh_wait` (default `30s`): how long a Git request may wait for a rebuild before receiving a retryable 503. Keep it below your reverse proxy's read timeout.
- `sync_timeout` (default `30m`): kills a materialization that hangs, so it cannot block later refreshes.

`GET /status` reports, per repository:

- `upstream`: the GitHub head at the last check.
- `served`: the upstream commit the cache was built from.
- `last_check`, `last_sync`, `refreshing`, `error`.

The cache is fresh exactly when `served == upstream`. To check from outside, compare the two heads; the first command prints the virtual head, the second the GitHub head:

```sh
curl -s https://subgit.gakoy.com/status | jq '."OWNER/REPOSITORY/FOLDER"'
git ls-remote https://subgit.gakoy.com/OWNER/REPOSITORY/FOLDER.git refs/heads/main
git ls-remote https://github.com/OWNER/REPOSITORY.git refs/heads/main
```

## GitHub OAuth App setup

Register a GitHub OAuth App with callback URL `https://HOST/auth/github/callback`, then provide `GITHUB_OAUTH_CLIENT_ID`, `GITHUB_OAUTH_CLIENT_SECRET`, and `SUBGIT_PUBLIC_URL=https://HOST` as service environment variables. The OAuth App must request `repo workflow`; the `workflow` permission is required when a selected directory contains `.github/workflows/`.

Users begin authorization at:

```text
https://HOST/auth/github?return_to=/OWNER/REPOSITORY/FOLDER.git
```

The callback creates an eight-hour opaque Git HTTPS password and displays a command that sets the remote's push URL. It is not a GitHub token. A push updates the virtual repository, then subgit projects each pushed commit into the selected folder in the upstream repository and pushes those commits to GitHub with the OAuth access token. The token stays in process memory and expires with the push session.

```sh
git clone https://HOST/OWNER/REPOSITORY/FOLDER.git
cd FOLDER
# complete the browser authorization above and set the callback's push URL
git add . && git commit -m "Update selected folder" && git push
```

## Operational limits

- Only public GitHub repositories and their `main` branch are currently supported.
- A virtual push succeeds only after its upstream projection succeeds. If GitHub rejects the projection—for example because the upstream branch moved—the virtual branch is rolled back and Git reports a conflict.
- The service projects each pushed commit's complete virtual tree into the selected directory, one upstream commit per pushed commit. Each upstream commit keeps its virtual commit's exact tree, author, committer, dates and message, plus `Subgit-*` trailers from which the pushed commit is rebuilt (see [Traceability](#traceability)). The rebuilt virtual repository restores the pushed commits byte for byte, GPG/SSH signatures included, so the pusher's history is never rewritten. Merge commits keep only their first parent, so a pushed merge is rewritten.
- Every rebuild re-filters the full upstream history. For a large repository, a fetch right after an upstream commit can receive the retryable 503 until the rebuild completes. Building `labri-progress/what-are-they-doing/paper` from scratch takes about 20 seconds.
- OAuth sessions are held in memory, so a service restart requires users to authorize again.
- Run this behind TLS. The callback-provided temporary password is stored in the Git remote's push URL.

See [SECURITY.md](SECURITY.md) before exposing an instance publicly.

## Container deployment

```sh
docker build -t subgit .
docker run --rm -p 8080:8080 -v "$PWD/data:/data" subgit
```
