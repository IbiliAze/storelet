# Plan status

The record of building [PLAN.md](PLAN.md). Newest session last. What users notice is in the [changelog](../CHANGELOG.md), and why things are as they are in the [ADRs](adrs/README.md).

## Phase board

| Phase | State | Open |
|---|---|---|
| 1 Skeleton | done | |
| 2 Core | done | |
| 3 Local disk | done | |
| 4 HTTP API | done | |
| 5 Signed uploads and links | done | |
| 6 S3 and R2 | done, with something open | no run on a real account |
| 7 Go client and CLI | done | |
| 8 GCS, then Azure | done, with something open | no run on a real account |
| 9 Cloudinary | done, with something open | tested against our own fake only; [ADR-0011](adrs/0011-a-files-path-is-its-cloudinary-public-id-extension-included.md) lists what an account has to show |
| 10 Finish | done, with something open | the release workflow has never run, and nothing is released |

## Not checked yet

- **Any provider's real service.** `make test-live` runs the whole suite on an account. Cloudinary comes first, because nothing but our own reading of its documentation stands behind it.
- **What a Cloudinary signature is good for.** One request by hand settles it, and with it whether buckets there could redirect: [ADR-0011](adrs/0011-a-files-path-is-its-cloudinary-public-id-extension-included.md) says which.
- **Whether Google's copy leaves out headers that a sender added.** The reference of its Java library says so, the page on the call does not, and the emulator keeps them. "what a sender adds is dropped" in the live run will tell.
- **What R2 does with a file that was stored as gzip.** [ADR-0010](adrs/0010-r2-is-a-backend-kind-of-its-own-on-the-s3-code.md) says where our knowledge of it comes from. "a file stored compressed" in the live run will tell.
- **The release workflow.** actionlint finds nothing wrong with it, and that is all. `ci.yml` runs on every push, and [its runs](https://github.com/IbiliAze/storelet/actions/workflows/ci.yml) say how it does.
- **`make servers`.** The compose file parses. The servers it names were run by themselves, in the same versions.
- **Installing** with Homebrew, from ghcr.io, or with `go install`: there is no release to install.
- **Windows.** Nothing is built for it or tested on it.

## Where the code is not what the plan says

| The plan | What was built | Why |
|---|---|---|
| The upload's id is kept with the object | `Marker`: any short text, given to `Put` and `Promote` | `copy` needs one too, for a hash of the source's etag |
| `Signer` makes uploads and download links | `UploadSigner`, which every backend has, and `Redirector`, which it may have | local disk has no links of its own. A bucket that redirects needs one, which is checked at the start |
| `ErrTooLarge` is one of the ports' errors | it is in `domain` | the upload rules answer with it as well |
| `hmacseal` | `aeadseal` | a signature would leave paths and etags readable in a ticket. Now they are encrypted |
| `azblob` | `azure`, as a package and as a `kind` | it is what people call it |
| Cloudinary's resource type comes from the extension | one type for each backend, `raw` unless set | a listing covers one type only, and `raw` is the one that returns the bytes as they were |
| The holding area is `_pending/<random id>` | `_pending/storelet-<random id>` | a folder called `_pending` can be older than storelet, and the sweep must not empty it |
| Conditional copies by ETag everywhere | by generation on GCS; Azure copies with Put Blob From URL | those are what the providers offer |
| Every provider can be redirected to | not Cloudinary: the start is refused | its reference does not rule out that a signature for reading a file also deletes it |
| On Cloudinary, `overwrite=false` stops a file from being swapped after its check | the move takes two steps, by way of a name that nobody knows | it did not, when two requests completed one upload at once |
| OpenTelemetry | an adapter of our own, `telemetry`, and a 14th ADR | the ready-made middleware records addresses, and storelet's hold tokens and names |
| | `config check --connect`, `shutdown_delay`, `cache_control` | operating it asked for them |
| `copy` reports what it skipped | it also reports files that only the other backend has | they would turn up in the bucket after the switch |
| A release checks the tag | it runs all of `ci.yml` on the tag | so that the two cannot drift apart |
| Four suites in `test/` | `binary`, `servers` and `site` besides, which are helpers | three suites start the built program |
| Commits by phase | one commit for all of it | the owner wanted to review everything first |
| Tests first throughout | the local disk's tests and code were written in one step | a slip, not a choice. The code was broken on purpose afterwards, in 16 ways. The tests missed one, and now there is a test for it |

## Settled while building

Small things that have no ADR:

- **A transfer has no time limit, only a limit on standing still** (`stall_timeout`). A large file over a slow line is not an attack.
- **A provider has five minutes to begin an answer,** because copying 5 GiB within it is one request, as long again for each next piece of it, and one minute to take the next bytes of an upload. Its SDK tries three times.
- **Providers are spoken to over HTTP/1.1.** HTTP/2 would put all requests on one connection, where an upload that is stuck can use up what the others may send.
- **`/readyz` does not ask the providers.** One of them being down must not take every bucket out of service.
- **A create-only write that is repeated after a lost answer may be told `already_exists`** about its own file. No provider offers a way to tell the two apart.
- **The seeds of the fuzz tests run with every test.** Longer runs are `make fuzz`.

## Session log

### 2026-12-23: all ten phases

**Built:** everything in the phase board.

**Checked:**

| Check | Where | Result |
|---|---|---|
| Every suite with the race detector: SeaweedFS as S3 and as R2, fake-gcs-server, Azurite, the built program, the attacks on it | Linux, amd64 | passes. 99.8% of the statements ran, helpers for tests left out: 3,186 of 3,192 |
| Every test that needs no server | macOS, arm64 | passes |
| The oldest Go that `go.mod` allows, 1.26.0 | Linux, amd64 | builds, and passes every test that needs no server |
| Formatting, linters, `go mod tidy`, known vulnerabilities | Linux, amd64 | nothing found |
| Fuzzing, two minutes for each of five parsers | Linux, amd64 | nothing found in 23.4 million tries |
| The suite as `r2`, by hand, on the local R2 that Cloudflare gives to developers (wrangler 4.177.0) | macOS | passes, but for three things in which that server is not like R2, below |
| A release build with nothing published | Linux, amd64 | four archives of 12 to 14 MB, completions for three shells, the cask |
| The container image, run as [the runbook](runbooks/deployment.md) says | Docker, arm64 | works read-only and without capabilities, as user 65532, in 16 MiB, and exits with 0 when stopped |
| The README's quick start and its JavaScript, typed in as they stand | macOS | work |
| The plan's checks by hand, 1 to 5 | macOS; the fifth in `test/e2e` | pass |
| Guards broken on purpose, one at a time | macOS | each was caught by a test |
| The code changed by a program that is not kept here, one condition, call or answer at a time, and each package held to its own tests | Linux, amd64 | 3,030 of 3,100 changes were noticed. The other 70 were read one by one, and make no difference that a test could see. Unchanged code ran 730 times in between, and always passed |
| The same, with a call replaced by one of the things that it is given | Linux, amd64 | 672 of 762 were noticed. The other 90 were read one by one: most change the wording of an error, and a few matter only in a power cut or at the exit |
| Load: 10 users for 10 seconds, on local disk, three times | one laptop that had other work | 337, 316 and 342 requests a second, none failed, 37 MB of memory at most |

**Found on the way, and fixed:** the config refused to start in a Kubernetes pod beside a Service called `storelet`; a mistake in a variable was reported without its name; `copy` stopped at a file that was deleted while it ran; and the runbook for containers led to a server that nobody outside could reach.

**Found by a review of the finished code, and fixed:** 24 things. Those that mattered most:

- `copy` said that all was well when files on a damaged disk were missing or cut short, and could write over another bucket's files.
- A second file, sent with the same signed request, could replace one that had been checked and completed. On Cloudinary, a file that nobody had checked could reach its key.
- A file declared `text/xsl` ran script on storelet's own address.
- The Go client took a deletion that was redirected for one that had worked, and could send its API key on to a provider.
- A provider that stopped reading held an upload's memory for as long as it liked, and an upload to S3 that was cut off left parts behind.
- A link with a slip in its address was written to the log whole, and refused tickets and links were missing from the audit log.
- Files that had been stored compressed arrived without saying so.

**Found by a second review, and fixed:** 19 things more. Those that mattered most:

- A small file sent to a slow provider broke its connection for every request after it. A caller could hold connections open with a body that never came, and a provider that stopped in the middle of an answer held storelet for ever.
- `copy` could take a file for a good copy that it had never checked. It passed on files that a disk had changed, stopped for good at one that could not be read, and left a corrected type behind.
- On Azure, one sender could keep the sweep from everybody's files, and on every backend the sweep would have emptied a folder called `_pending` that was there before storelet.
- S3's answer for "try again" was taken for "a file is there", and Azure's word for a lease for "the file has changed".
- On Cloudinary, an answer that was lost while a file was moved made the upload look as if it had never arrived.
- A private bucket could be given a `cache_control` that let any cache share its files, and a `DELETE` with `If-Match` was carried out without looking at the condition.
- The conformance suite had gaps: large files in the race for a new name, a cancelled request on four of six calls, and what is left of a file that is replaced.

**Found after that, by running it in other ways, and fixed:**

- What an S3 server sent was passed on without a look at whether it was the file, or the part that was asked for. R2 is said to unpack files that were stored as gzip, and the local R2 changes them as well. The part of an upload that is checked could have been other bytes than those that were kept.
- On S3 and Azure, an answer that was no listing passed for an empty one. On S3, a listing that was cut short passed for the whole. `copy` could have said that all was well with part of a bucket.
- A file whose body writes itself in one go would have had one time limit for the whole of it.
- A token with a line break in it still opened, against [ADR-0003](adrs/0003-there-is-no-database-what-must-be-remembered-travels-in-sealed-tokens.md).
- `ls` printed its times in UTC without saying so, and a link asked to last too long was refused without a word about the limit.
- Of several mistakes in the rules, the key hashes, a bucket or a backend, only the first was reported, against [ADR-0002](adrs/0002-callers-name-a-bucket-and-config-decides-which-backend-holds-it.md). Now each has a line, and every line says what it is about.
- On Cloudinary, a request could hear that an upload was missing if a move of it began, failed and was undone while the request was on its way. On a busy machine, one run of the suite in thirty showed it.
- The tests left their buckets on the server that stands in for S3. After some 46 runs it had no room, and refused every file. That also made an earlier count of the changes noticed in the S3 adapter too high. On a server that holds, four gaps in its tests showed, and are closed. The adapter was right in all four places.
- R2's jurisdiction `us` was refused. Cloudflare has had it since August.
- The example for Cloudinary allowed larger files than a free account takes.
- A test of how long a provider may take failed on Linux only, which accepts up to ten megabytes that nobody has read yet. Limits on time are now tested in fake time.

**Where Cloudflare's local R2 is not like R2:** it cannot read the list of parts as Amazon's SDK writes it, though Cloudflare documents R2 with that SDK; it completes a large upload without looking at `If-None-Match`, which R2 is documented to heed; and its web server changes files that were stored compressed. storelet refuses those.

**Next, in this order:**

1. Run `make test-live` on Cloudinary, then R2, then the others. Put the dates in the README's table.
2. Follow [releasing](runbooks/releasing.md) from "Once, before the first release".
