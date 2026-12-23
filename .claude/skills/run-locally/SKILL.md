---
name: run-locally
description: Run storelet on this machine and use it by hand, with files on disk or against the test servers. Use when trying a change against a real process, reproducing a report, or showing how something behaves. Not for the test suites (run-tests), and not for running it for real (docs/runbooks/deployment.md).
---

# Run storelet locally

## When to use

A test says that a rule holds. Running it shows what a person sees: messages, headers, the log.

## Before you start

- Work in a folder of its own, outside the repository, so that no config, key or file of the trial ends up in a commit.
- Pick a free port. 8080 is often taken: `serve --listen` and `STORELET_PUBLIC_URL` change it.

## Steps

1. **Build:** `make build`, which writes `bin/storelet`. Put `$PWD/bin` in your `PATH` before you leave the folder.
2. **Make a config:**

   ```bash
   mkdir -p /tmp/try-storelet && cp examples/local.yaml /tmp/try-storelet/storelet.yaml
   cd /tmp/try-storelet
   storelet keys new                       # the key and its hash
   ```

   Put the hash under `key_hashes`.
3. **Start it:**

   ```bash
   export STORELET_SIGNING_KEYS="$(openssl rand -base64 48)"
   storelet config check --connect && storelet serve
   ```

   The log is on standard error, and the audit log on standard output.
4. **Use it** from another terminal:

   ```bash
   export STORELET_URL=http://localhost:8080 STORELET_API_KEY=stl_…
   storelet put some.pdf receipts/
   storelet upload some.png avatars/       # the signed way: start, send, complete
   curl -i "$STORELET_URL/v1/buckets/avatars/objects/some.png"
   ```

5. **Against a provider's API** instead of the disk: `make servers`, then a backend that points at one. For S3:

   ```yaml
   backends:
     main: { kind: s3, bucket: try, endpoint: 'http://127.0.0.1:8333', path_style: true, access_key_id: storelet }
   ```

   with `STORELET_BACKENDS__MAIN__SECRET_ACCESS_KEY=storelet-secret`. The bucket has to exist, because storelet does not make one:

   ```bash
   curl -X PUT --aws-sigv4 aws:amz:us-east-1:s3 --user storelet:storelet-secret http://127.0.0.1:8333/try
   ```

6. **Stop it** with Ctrl-C, and delete the folder.

## Checks

- `curl localhost:8080/readyz` answers 200.
- What went in comes out: `cmp some.png <(curl -s "$STORELET_URL/v1/buckets/avatars/objects/some.png")`.
- For something a caller is refused, the `request_id` of the answer finds the reason in the log.

## Done when

You have seen the behaviour you were after, and nothing of the trial is left: no process, no folder, no file in `git status`.
