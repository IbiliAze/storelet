# Security

## Reporting a vulnerability

Please report it in private, with **Report a vulnerability** under the repository's [Security tab](https://github.com/IbiliAze/storelet/security/advisories/new). Say what you did, what happened, and which version it was. Do not open an issue, and do not try it on somebody else's storelet.

There is no set time for an answer. Once there is a fix, it is released with a note that says who found it, unless you would rather not be named.

## Supported versions

The newest release. Before 1.0 there are no fixes for older ones.

## The threat model, in brief

storelet holds the keys to somebody's storage, and takes files from people nobody knows. What it defends:

- **Files in private buckets,** from anybody without a rule or a link.
- **One client's files,** from another client.
- **People who open a file,** from what somebody else has uploaded.
- **The providers' keys and storelet's own,** from everybody.

It trusts whoever writes its config, the machine it runs on, and the providers. These are not its business, and somebody has to see to them:

- **TLS and limits on how often one address may call:** the proxy in front.
- **What is in a file, beyond its type.** storelet reads the first bytes. It does not look for viruses, and a real picture can carry something after its end.
- **Who holds a link.** A link is a permission: whoever has it can read that one file until it expires.
- **What your own users may see.** storelet knows apps, not people.

## The controls

| Control | Where | Held by |
|---|---|---|
| What no rule allows is denied | `decide` in `internal/app/service.go` | `TestWhoMayDoWhat` |
| A bucket you have no part in looks like one that is not there | the same | `TestNobodyLearnsWhichBucketsExist` |
| A rule for a folder stops at that folder | `internal/app/policy.go` | `TestARuleStopsAtItsPrefix` |
| Config holds hashes of API keys, and keys have 256 random bits | `internal/app/keys.go` | `TestKeyring` |
| Tokens can be neither read, changed nor used for something else | `internal/adapters/driven/aeadseal` | `TestForgedTokens`, `TestTokensShowNothing`, `FuzzOpen` |
| A ticket is of use only to the client it was made for | `internal/app/upload.go` | `TestATicketIsNoUseToAnybodyElse` |
| A client that loses its access takes its links with it | `internal/app/link.go` | `TestALinkIsOnlyAsGoodAsTheClientBehindIt` |
| No key can lead out of its bucket, or into the holding area | `internal/domain/names.go` | `TestPathTricks`, `FuzzParseKey` |
| Two buckets cannot hold the same files, and no copy goes over another bucket | `holder` in `internal/app/service.go` | `TestNoTwoBucketsHoldTheSameFiles`, `TestCopyRefusals` |
| A file is what it says it is, both ways in | `internal/domain/media.go` | `TestDisguisedFiles` |
| Only the bytes that were checked get in | `Promote` in every backend, `fileSize` in `internal/adapters/driven/s3` | `TestAnUploadSwappedDuringTheCheck`, `TestOnlyTheFileThatWasCheckedIsMoved`, `TestAnAnswerThatIsNotTheFile`, and "swapped after the check" and "promoted by many at once" in the conformance suite |
| A signed request that still works cannot change the file that was sent with it and checked | `internal/app/upload.go` | `TestACompletedUploadIsNotReplacedByASecondFile` |
| Nobody can keep the sweep from the files of others | `internal/app/sweep.go`, `Delete` in `internal/adapters/driven/azure` | `TestSweepGoesPastAFileThatStays`, `TestDeletingAFileWithSnapshots` |
| Headers that a sender adds to a signed upload are dropped | `Promote` in every backend | "what a sender adds is dropped" in the conformance suite |
| Nobody is given a signature that may be good for more than it is for | `internal/adapters/driven/cloudinary` | `TestItHandsOutNoLinks` |
| Size limits hold while a file streams | `internal/app/put.go` | `TestPutNeverReadsPastTheLimit` |
| A browser never runs an uploaded page | `fileHeaders` in `httpapi/objects.go` | `TestDisguisedFiles`, `TestARiskyFileIsNeverRedirected`, `TestARiskyFileIsOnlyEverADownload`, `TestOnlyHarmlessTypesGoWithoutASandbox` |
| No cache on the way may share a private bucket's files | `keepsPrivate` in `internal/config/config.go` | `TestWhatAPrivateBucketMayTellCaches`, `TestMistakesNameTheSetting` |
| Request headers cannot change where links point | `public_url` alone makes them | `TestHeadersSteerNothing` |
| Someone who sends or reads too slowly is cut off | `internal/adapters/driving/httpapi/middleware.go` | `TestHowLongACallerMayTake`, `TestAStalledUploadIsCutOff`, `TestADownloadNobodyReadsIsCutOff`, `TestAnAnswerDoesNotWaitForABodyThatNeverComes` |
| So is a connection that asks for nothing, or never ends its headers | `Serve` in `cmd/storelet/operator.go` | `TestAConnectionIsNotHeldForNothing`, `TestHeadersHaveALimit` |
| A provider that hangs does not hold storelet up | `cmd/storelet/outbound.go`, `operator.go` | `TestHowLongAProviderMayTake`, `TestAProviderThatStopsTaking`, `TestNothingIsSentOrAwaitedWithoutALimit`, `TestASweepThatHangsIsGivenUp` |
| The Go client gives its key to storelet alone, and not in the clear | `client/client.go` | `TestTheKeyStaysWithStorelet`, `TestTheKeyIsNotSentInTheClear` |
| Refusals are in the audit log, forged and expired tickets and links too | `internal/app/service.go` | `TestTheAuditRecordSaysHowItWent`, `TestTickets`, `TestForgedLinks` |
| No secret is in the log, the audit log, errors or telemetry | `middleware.go`, `problem.go`, `telemetry` | `TestNothingSecretIsWrittenDown`, `TestTheLogHoldsNoSecrets`, `TestFailuresOfABackend`, `TestWhatIsToldOfARequest`, `TestWhatIsToldOfABackend`, `TestAWrongSecretIsNotRepeated` |
| A secret in the config file stops the start | `internal/config/load.go` | `TestSecrets` |
| The code can reach no known vulnerability | `make audit`, on every change and every release | CI |
| A release comes from this repository's CI | `.github/workflows/release.yml` | `gh attestation verify` |
| CI runs the actions that somebody looked at, and no others | `.github/workflows/` | `TestActionsArePinned` |

The container has no shell and runs as an ordinary user, and storelet needs no permission from the machine but to reach the network, and to write to a `local` backend's folder.

## If something leaks

[Changing a key](docs/runbooks/rotate-a-key.md) says what to do first for an API key, a signing key and a provider's key.
