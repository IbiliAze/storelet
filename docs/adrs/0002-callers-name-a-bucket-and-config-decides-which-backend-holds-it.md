# ADR-0002: Callers name a bucket, and config decides which backend holds it

- **Status:** Accepted
- **Date:** 2026-12-23
- **Plan references:** "What the owner decided", "Config"

## Context

One company's files are rarely all in one place: receipts belong somewhere cheap and private, pictures sit at an image host, and a test server has only a disk. Something has to say which goes where. If the caller says it, every app is tied to the answer.

## Decision

- **A bucket is a name in the config**, with the backend it is on, its folder there, its limits and its rules. Callers know bucket names. No answer, error or link names a backend or its kind.
- **Many backends, one instance.** A backend has a name of its own, so two may be of the same kind.
- **A file is at `<backend's prefix>/<bucket's path>/<key>`.** `path` is the bucket's name unless set, and `/` is all of the backend. All three together can be as long as the provider allows a name to be. A prefix or a path that leaves no room stops the start, and a key that does not fit is refused.
- **No two buckets may overlap.** Every adapter's config has a `Location()` that names the real place, however the config spells it. If one bucket's place is inside another's, storelet does not start: a rule about one would say nothing about the way in through the other.
- **A mistake stops the start and names the setting.** A setting nobody knows is a mistake, and so is a `STORELET_` variable that matches none. Every mistake in the file is reported at once, a line for each. What is wrong inside a backend shows when the rest of the file is right. The variables that Kubernetes gives a pod for a Service called `storelet` are passed over, because nobody chose them.
- **Secrets never sit in the config file.** A setting tagged `secret:"true"` is refused there. It comes from the environment, such as `STORELET_BACKENDS__MAIN__ACCOUNT_KEY`, or from a file that `<setting>_file` names.

## Consequences

**Positive**

- A bucket changes provider with one line of config, and no caller notices.
- The config can be committed: there is nothing in it to hide.

**Negative / trade-offs**

- Changing a bucket needs a restart. There is no admin API and no reload.
- A variable's name cannot have a hyphen in it and a bucket's can, so the settings of such a bucket can only be in the file. So can the list of clients.

## Alternatives considered

- **Let the caller pick a provider** per request. It is the coupling this program exists to remove.
- **One backend per instance.** Simpler, but then every app needs to know several addresses, and moving a bucket means changing its callers.
- **A general config library.** It would read the file and the environment, and still not refuse unknown names or a secret in the wrong place, which is most of what `internal/config` does.

## How it shows up in the code

- `internal/config/config.go` is the reference for every setting; `load.go` puts the sources together.
- `internal/app/service.go`: `New` and `holder`, held by `TestNoTwoBucketsHoldTheSameFiles` in `service_test.go`.
- `internal/config/config_test.go`: `TestSecrets`, `TestMistakesNameTheSetting`, `TestEveryMistakeIsReportedAtOnce`, `TestAKubernetesServiceOfTheSameName`.
- `cmd/storelet/main_test.go`: `TestMistakesStopTheBoot`, `TestEveryMistakeSaysWhichBackendItIsAbout`, and `TestExamples`, which starts from every file in `examples/`.
