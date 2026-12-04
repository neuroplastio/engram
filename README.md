# engram

*The trace a memory leaves.* Release channels as an append-only journal: what a
project published, what it took back, and one signed manifest per build —
in a text format you can read with `grep` and verify with `ssh-keygen`.

```
engram version=1 kind=journal
channel project=acme name=dev
publish seq=1 commit=1f3e9aa0… version=26.09.20-dev.1f3e9aa time=2026-09-20T18:02:11Z min_enboot=1
scrap seq=2 commit=1f3e9aa0… time=2026-09-21T08:50:12Z reason=broken
publish seq=3 commit=a7072af3… version=26.09.21-dev.a7072af time=2026-09-21T09:10:55Z min_enboot=1
```

[`SPEC.md`](SPEC.md) is the contract. This repository holds four things built
on it:

| | |
| --- | --- |
| **the library** — `neuroplast.io/engram` | what a client imports to follow a channel and believe only what a pinned key signed. |
| **the publisher** — `cmd/engram` | what a release workflow calls: upload to any S3-compatible bucket, sign, record. |
| **enboot** — [`neuroplast.io/engram/enboot`](enboot/) | what a program embeds to replace itself without losing what it is running. Its own module. |
| **enlaunch** — [`neuroplast.io/engram/enlaunch`](enlaunch/) | what a program's thin launcher is built from: a binary a package manager can own, which fetches the program from its channel and hands over to it. Its own module. |

**The root and enboot have no dependencies** — their `go.mod` files require
nothing, and enlaunch requires only the root.
S3 and KMS are a handful of HTTPS requests signed by [`sigv4/`](sigv4/), not an
SDK.

engram releases itself, with itself: every push to `main` is a build on
`pkg.neuroplast.io/engram/dev`, published by the binary built from that commit.

## How it works

### What a channel is

Two files move and only point. One file per build never changes, and is the
only thing that is signed.

```mermaid
flowchart LR
    subgraph moving["rewritten on every publish · unsigned · 60 s cache"]
        head["<b>head</b><br/>the newest live build"]
        journal["<b>journal</b><br/>publish · scrap · expire<br/>oldest first, append-only"]
    end
    subgraph build["builds/&lt;commit&gt;/ · immutable · cached forever"]
        manifest["<b>manifest</b><br/>project · channel · seq · commit<br/>size + sha256 of every artifact"]
        sig["<b>manifest.sig</b><br/>OpenSSH signature"]
        artifacts["artifact files"]
    end
    latest["<b>latest/</b><br/>a copy of the newest build's files<br/>one URL per artifact, for curl"]
    key(["Ed25519 key<br/>pinned in the client"])

    head -- "commit" --> manifest
    build -. "mirrored" .-> latest
    journal -. "every commit, and what became of it" .-> manifest
    sig -- "signs" --> manifest
    manifest -- "sha256" --> artifacts
    key -- "verifies" --> sig
```

### Publishing

Everything a client could be pointed at exists before anything points at it,
and the journal is written conditionally, so two publishers cannot overwrite
each other.

```mermaid
sequenceDiagram
    autonumber
    participant CI as release workflow
    participant S3 as bucket
    participant KMS as signing key

    CI->>S3: GET journal
    S3-->>CI: journal + its version tag
    Note over CI: seq = last + 1<br/>build the manifest
    CI->>S3: PUT builds/#lt;commit#gt;/ artifacts
    CI->>KMS: sign(manifest)
    KMS-->>CI: signature — the private key never leaves
    CI->>S3: PUT manifest, manifest.sig
    Note over CI: append publish<br/>append expire for builds past retention
    CI->>S3: PUT journal  (If-Match: version tag)
    alt someone else published first
        S3-->>CI: 412 — start again from step 1
    else
        CI->>S3: PUT head
        CI->>S3: DELETE the expired builds' files
    end
```

### Updating

The head says where to look. The manifest says whether to believe it.

```mermaid
sequenceDiagram
    autonumber
    participant C as client
    participant CDN as pkg.example.org

    C->>CDN: GET head
    CDN-->>C: newest live commit (unsigned)
    C->>CDN: GET builds/#lt;commit#gt;/manifest and manifest.sig
    Note over C: signature by a pinned key?<br/>project, channel, commit the ones I asked for?<br/>seq higher than the last one I accepted?
    alt any check fails
        Note over C: refuse — nothing is installed
    else
        C->>CDN: GET the artifact for my os/arch
        Note over C: size and sha256 match the manifest?
        Note over C: install · remember seq
    end
```

"A build of *my* commit" skips the first step: `GET builds/<commit>/manifest`
directly, and a 404 means *not live on this channel*.

### The life of a build

```mermaid
stateDiagram-v2
    direction LR
    [*] --> live: publish
    live --> scrapped: scrap
    live --> expired: expire
    scrapped --> [*]
    expired --> [*]
    note right of live
        The newest live build never expires.
        A commit is published at most once.
    end note
    note right of scrapped
        Withdrawn. Files deleted.
        Hosts running it should update.
    end note
    note right of expired
        Superseded for longer than the retention.
        Files deleted. Nothing is wrong with it.
    end note
```

## Why it looks like this

- **No JSON, no quotes.** The grammar is a split on spaces and a split on `=`,
  because one of its readers is meant to be a binary that is almost never
  updated.
- **A journal, not a list.** A list of live builds cannot tell you whether your
  build was withdrawn or is merely old. A journal can, and says when and why.
- **Builds are addressed by commit.** "A build of *my* commit" is one request
  and no index. A replaced release is a new path, so nothing is ever
  invalidated in a cache.
- **Only the manifest is signed**, once, when it is built. The files that move
  just point; what they point at says whether to believe them.
- **OpenSSH signatures.** The verifier is a few length-prefixed fields around
  one Ed25519 check, and the tool to check a release by hand is already on
  every Mac and Linux machine.

## Following a channel

```go
c := &engram.Client{Base: "https://pkg.example.org", Project: "acme", Channel: "dev", Keys: pinned}

m, err := c.Latest(ctx, accepted) // nil, nil: nothing newer
a, _ := m.Find("acme", runtime.GOOS, runtime.GOARCH)
data, err := c.Download(ctx, m, a) // size and sha256 checked

m, err = c.Manifest(ctx, myCommit) // "a build of my commit"; engram.ErrNotLive if there is none
```

## Publishing

```sh
engram publish --bucket my-releases --kms alias/release-signing \
  --project acme --channel dev --retention 720h \
  --commit "$(git rev-parse HEAD)" --version "$VERSION" \
  --time "$(git show -s --format=%cI HEAD)" \
  acme/linux/amd64=dist/acme_linux_amd64.tar.gz \
  acme/darwin/arm64=dist/acme_darwin_arm64.tar.gz

engram scrap  --bucket my-releases --project acme --channel dev --commit <40 hex> --reason broken
engram pubkey --kms alias/release-signing --identity release@example.org   # an allowed_signers line
engram verify --url https://pkg.example.org --project acme --channel dev --signers allowed_signers --fetch
engram verify ... --local dist   # right after publish: no download
```

- **Verifying.** `verify` checks the signature, manifest and commit. `--fetch`
  also downloads every artifact through the server. `--local <dir>` is for the
  job that just built them: it hashes the files in `<dir>` (named as published)
  against the signed manifest, then asks the server for each one's HEAD (status,
  `Content-Length`) and its first and last 64 KiB, which must equal the local
  file's. A missing artifact, or an object that is not this build's (a stale
  cache), fails; about 128 KiB an artifact instead of all of it.
- **Where.** `--bucket` is a bucket of any S3-compatible service; `--endpoint`
  names one that is not AWS (R2, MinIO, …). `--dir` publishes into a directory
  instead, for a dry run. The service must honour conditional writes
  (`If-Match`, `If-None-Match`): that is what makes two concurrent publishers
  safe.
- **The cache.** `--cloudfront <distribution>` names a CloudFront distribution
  in front of the bucket. Builds are served as immutable, so a cache goes on
  serving one after its files are deleted; with this, `scrap` and an expiry
  purge `builds/<commit>/` as well. Without it, withdrawing a build takes
  effect only where nobody had fetched it yet.
- **The key.** `--kms` signs with an Ed25519 key in AWS KMS, which cannot be
  exported — there is no secret to store. `--key-file` signs with an
  unencrypted OpenSSH key instead, for anyone without a KMS.
- **Credentials** are the standard environment variables, and only those:
  `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`. In CI,
  `aws-actions/configure-aws-credentials` exports them from an OIDC role. On a
  workstation: `eval "$(aws configure export-credentials --format env)"`.

Re-running `publish` for a commit that is already in the journal succeeds
without doing anything, so a release workflow can be retried.

## Installing from a channel

[`install.sh`](install.sh) installs a binary from a channel with `curl`,
`ssh-keygen`, `sha256sum` and `tar` — you do not need engram to check engram.
The key is pinned by the caller, never fetched. It installs from the `stable`
channel unless `ENGRAM_CHANNEL=dev` says otherwise: `dev` gets a build for every
commit of main, `stable` only the ones the maintainer promotes, by pushing a tag
named for its day (`26.10.15`) on a commit of main. The tag's release publishes
that commit to `stable`, versioned by the tag, and replaces the installer —
which is why a push to main cannot change what other projects release with.

```yaml
- name: Install engram
  env:
    ENGRAM_SIGNERS: release@neuroplast.io namespaces="engram" ssh-ed25519 AAAA…
  run: curl -fsS https://pkg.neuroplast.io/engram/install.sh | sh -s -- engram ./bin
```

## Keeping a host on a channel

`engram follow` is a service that watches a channel and keeps one program on
it: it installs each newer signed build, restarts the program, checks that it
came up, and goes back to the build before when it did not. Linux with systemd;
elsewhere give it a `restart` and a `health` command. A config per program:

```ini
# acme.conf: its name is the instance's, engram-follow@acme
url = https://pkg.example.org
project = acme
channel = dev
signer = release@example.org namespaces="engram" ssh-ed25519 AAAA…
unit = acme.service
listen = tcp:443 udp:443
require = /etc/acme/secret
```

```sh
engram follow install acme.conf     # as root: config, unit, enable, start
journalctl -u engram-follow@acme    # one line per decision
```

The program's unit runs the build in the follower's home:
`ExecStart=/var/lib/engram/acme/bin/acme`.

| key | default | |
| --- | --- | --- |
| `url`, `project`, `channel` | required | the channel |
| `signer` | required, repeatable | an allowed_signers line: the pinned key |
| `artifact` | the project | the artifact, and the file name in `bin/` (a `.tar.gz` is unpacked) |
| `home` | `/var/lib/engram/<name>` | `builds/<commit>/`, the `bin` link, `state` |
| `unit` | | the unit to restart; it must be `active` to count as up |
| `restart` | `systemctl restart <unit>` | a shell command instead |
| `listen` | | `tcp:PORT`, `udp:PORT`: sockets the unit's main process must hold |
| `health` | | a shell command that succeeds when the program is up (`$MAINPID` is set) |
| `health_timeout`, `settle` | `30s`, `5s` | how long it has to come up, and then to stay up as the same process |
| `interval`, `jitter` | `5m`, `1m` | how often the head is asked (with `If-None-Match`) |
| `delay` | `0` | install a build only this long after this host first saw it |
| `require` | | repeatable: nothing is installed until the path exists |
| `pause` | `<home>/pause` | nothing is installed while it exists |
| `token_file` | | a private channel's token |
| `self` | `false` | this config follows engram itself |

An unknown key is an error.

- **Restarting.** The follower asks and waits, however long that takes:
  draining is the program's job (`KillSignal=`) and the limit the service
  manager's (`TimeoutStopSec=`). The health window starts when the restart
  returns. A follower stopped in the middle finishes the job when it starts
  again, without a second restart if the unit already runs the new build.
- **A build that does not come up** is refused, never tried again, and the one
  before it is put back. `engram follow allow <config> <commit>` takes it off
  the list.
- **By hand.** `touch <home>/pause` holds. `engram follow rollback <config>`
  refuses the installed build and goes back one. `once` looks now; `check`
  verifies the config and the channel and changes nothing.
- **Several sites.** Give one no `delay` and the others some: a build scrapped
  while they wait is never installed on them.

### engram following itself

```ini
# engram.conf
url = https://pkg.neuroplast.io
project = engram
channel = stable
signer = release@neuroplast.io namespaces="engram" ssh-ed25519 AAAA…
self = true
```

`engram follow install engram.conf` fetches engram into its home and points
every follower's unit there. A newer build must first pass its own
`engram follow check` on every config in `/etc/engram/follow`, or it is
refused and nothing changes. Then `bin` moves, and each follower, between two
looks at its channel, exits and is started again on the new binary. A build
that passes the check and fails later is not rolled back by itself:
`/var/lib/engram/engram/builds/<previous>/engram follow rollback
/etc/engram/follow/engram.conf`. So follow `stable`.

## Private channels

A channel can be served only to whoever holds a token: builds that are not out
yet. engram does not enforce it — whatever serves the channel does, and answers
401 without the token ([what it must get right](SPEC.md#private-channels)).
The client sends it and checks the signature exactly as before.

```go
c := &engram.Client{Base: "https://pkg.example.org", Project: "acme", Channel: "preview", Keys: pinned, Token: token}
// engram.ErrUnauthorized without the right one
```

`engram verify` and `install.sh` read it from `ENGRAM_TOKEN` — the
environment, never a flag, which would show it in `ps`. By hand:
`curl -H "Authorization: Bearer $ENGRAM_TOKEN"`.

## Just the newest build

```sh
curl -fsSLO https://pkg.example.org/acme/dev/latest/acme_linux_amd64.tar.gz
```

`latest/` is a copy of the newest live build's files — its `manifest` and
`manifest.sig` included, so the recipe below works on it too. Sixty-second
cache, like `head`. A program that pins the key should still go through `head`.

## Checking a release by hand

```sh
curl -sO https://pkg.example.org/acme/dev/builds/<commit>/manifest
curl -sO https://pkg.example.org/acme/dev/builds/<commit>/manifest.sig
ssh-keygen -Y verify -f allowed_signers -I release@example.org -n engram \
  -s manifest.sig < manifest
sha256sum acme_linux_amd64.tar.gz   # compare with the manifest's artifact line
```

## Development

```
make check    # gofmt, vet, tests — ssh-keygen is the oracle for signatures, and
              # enboot is tested by a tenant that really replaces itself
make build    # bin/engram, bin/enboot
make dist     # reproducible release tarballs for every platform
```
