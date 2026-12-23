# Changelog

What changed for people who use storelet, newest first. Versions follow [Semantic Versioning](https://semver.org): the HTTP API, the config file and the Go client are what counts. Before 1.0, the second number goes up when one of them changes in a way that can break you, and the entry says what to do about it.

## Unreleased

The first version.

- An HTTP API to store, fetch, list and delete files, with ranges, etags and writes that only make new files. It is described by an OpenAPI document.
- Signed uploads, which go from the browser to the provider and appear only once they have been checked.
- Links to private files that expire, always on storelet's own address, whether the bucket streams files or redirects to the provider. Local disk and Cloudinary cannot redirect.
- Backends for Amazon S3 and servers like it, Cloudflare R2, Google Cloud Storage, Azure Blob Storage, Cloudinary and local disk.
- Limits on size and type for every bucket, checked against the files' own bytes.
- API keys, with rules for each client by bucket, folder and action, and an audit log.
- `storelet copy`, to move a bucket to another backend, and files that were there before storelet served where they are.
- A command line for running a server and for using one, and a Go client.
- Traces and metrics over OpenTelemetry, off unless they have somewhere to go.
