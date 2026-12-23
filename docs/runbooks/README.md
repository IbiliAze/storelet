# Runbooks

How to operate storelet. Each one says what to do, in order, and how to tell that it worked.

| Runbook | For |
|---|---|
| [deployment.md](deployment.md) | Running it for real: the config, the secrets, a container or a service, the proxy in front, several copies, upgrades, backups |
| [configure-a-backend.md](configure-a-backend.md) | Amazon S3 and servers like it, Cloudflare R2, Google Cloud Storage, Azure Blob Storage, Cloudinary, local disk: the least access each needs, uploads from a browser, and trying it on a real account |
| [move-a-bucket.md](move-a-bucket.md) | Moving a bucket's files to another provider while every saved link goes on working |
| [rotate-a-key.md](rotate-a-key.md) | Changing an API key, a signing key or a provider's key, as routine or after a leak |
| [uploads-that-do-not-complete.md](uploads-that-do-not-complete.md) | What each answer to a signed upload means, uploads a browser blocks, and files left in the holding area |
| [monitoring.md](monitoring.md) | The two probes, the log, the audit log, OpenTelemetry, and what is worth an alert |
| [releasing.md](releasing.md) | For maintainers: the first release, every release after it, and what to do when one goes wrong |
