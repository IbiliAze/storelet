# storelet

One address for every app's files, whichever provider holds them.

Apps that keep pictures, films and documents each end up with their own code for a storage provider: signing, uploading, deleting, checking types. Changing the provider means changing every app, and every address they have saved. storelet stands in between. An app stores a file in a **bucket** by its name, and storelet's config says which provider that bucket is on.

- **Six kinds of storage:** Amazon S3 and servers like it, Cloudflare R2, Google Cloud Storage, Azure Blob Storage, Cloudinary, and local disk. One storelet can use any number of them.
- **Addresses that last.** Every link is storelet's own. Move a bucket to another provider, and what apps have saved goes on working.
- **Two ways in.** Files go through storelet, or straight from the browser to the provider with a signed request. Either way, nothing appears under its name before its bytes have been checked.
- **Checked, never changed.** A program that calls itself `photo.png` is refused. What comes back is what went in, byte for byte.
- **Nothing to look after.** One program and a config file: no database, and no state.
- **Rules for each app:** which buckets, which folders, and whether it may read, write, delete or list. Everything is written to an audit log.

It does not resize or convert, and it has no web page of its own.

## Try it

It takes a few minutes and keeps its files in a folder of the one you start it in.

```sh
git clone https://github.com/IbiliAze/storelet && cd storelet
make build && export PATH="$PWD/bin:$PATH"

storelet keys new                                        # prints a key and its hash
cp examples/local.yaml storelet.yaml                     # put the hash under key_hashes
export STORELET_SIGNING_KEYS="$(openssl rand -base64 48)"
storelet serve
```

In another terminal, with the same `PATH`:

```sh
export STORELET_URL=http://localhost:8080 STORELET_API_KEY=stl_…      # the key

storelet put may.pdf receipts/u/42/        # a file of yours
storelet ls receipts
storelet link receipts/u/42/may.pdf        # opens in any browser for 15 minutes
storelet put me.png avatars/               # avatars is public:
curl -O http://localhost:8080/v1/buckets/avatars/objects/me.png
```

## Use it from an app

Everything is HTTP. This stores a file, and a listing, a download and a deletion are just as short:

```sh
curl -T may.pdf -H "Authorization: Bearer $STORELET_API_KEY" \
  https://media.example.com/v1/buckets/receipts/objects/u/42/may.pdf
```

To have a browser send a file straight to the provider, the app asks for a signed request, passes it on, and says when the file has been sent:

```js
// on the app's server, which has the API key
const upload = await call("POST", "/v1/buckets/avatars/uploads", {
  key: "u/42/me.png", content_type: file.type, size: file.size,
});

// in the browser. A request with fields, as Cloudinary's has, is sent as a form
const { method, url, headers } = upload.request;
await fetch(url, { method, headers, body: file });

// on the server again: the file is checked, and appears under its name
const object = await call("POST", "/v1/uploads/complete", { ticket: upload.ticket });
```

- [The API's description](api/openapi.yaml) is an OpenAPI document. A running storelet serves it at `/v1/openapi.yaml`.
- [client/](client) is a Go client that needs nothing but the standard library: `go get github.com/IbiliAze/storelet/client`.
- `storelet put`, `get`, `ls`, `stat`, `link`, `upload` and `rm` do the same from a script.

## Where files can go

| `kind` | Provider | Tested against | On a real account |
|---|---|---|---|
| `s3` | Amazon S3, and servers that speak its API | SeaweedFS | not yet |
| `r2` | Cloudflare R2 | SeaweedFS, set up as R2 is | not yet |
| `gcs` | Google Cloud Storage | fake-gcs-server | not yet |
| `azure` | Azure Blob Storage | Azurite | not yet |
| `cloudinary` | Cloudinary | a fake of our own, because there is no server to test against | not yet |
| `local` | this machine's disk | a disk | there is none |

Files on Cloudinary and on local disk always come through storelet. Those on the others can also be fetched from the provider, by way of a redirect.

Every kind passes [the same suite](test/conformance/conformance.go). An emulator is not the provider, though, so run `storelet config check --connect` before you rely on one, and [the whole suite on your own account](docs/runbooks/configure-a-backend.md#the-whole-test-on-a-real-account) if you can. Reports of either are welcome.

## Run it for real

```sh
docker run -p 8080:8080 -v "$PWD/storelet.yaml:/etc/storelet/storelet.yaml:ro" \
  -e STORELET_SIGNING_KEYS -e STORELET_BACKENDS__MAIN__SECRET_ACCESS_KEY ghcr.io/ibiliaze/storelet:latest
```

There is also `brew install --cask ibiliaze/tap/storelet`, archives for Linux and macOS on the [releases page](https://github.com/IbiliAze/storelet/releases), and `make build` in a clone. Images, archives and the cask exist from the first release on.

A config for R2 looks like this. [examples/](examples) has one for every kind:

```yaml
listen: ':8080'
public_url: https://media.example.com

backends:
  main: { kind: r2, account_id: 0123456789abcdef0123456789abcdef, bucket: example-media, access_key_id: 0123456789abcdef0123456789abcdef }

buckets:
  avatars:
    backend: main
    visibility: public # anybody can read, at an address that never changes
    delivery: redirect # readers are sent to the provider, so its bandwidth is used
    max_bytes: 5MiB
    allowed_types: [image/png, image/jpeg, image/webp]

clients:
  - name: web
    key_hashes: ['sha256:…'] # from `storelet keys new`
    allow:
      - { bucket: avatars, prefix: u/, actions: [write, delete] }
```

Secrets never go into this file: storelet refuses to start if one does. They come from the environment, or from files that the config names. Every setting is described in [internal/config/config.go](internal/config/config.go).

| To | Read |
|---|---|
| run it behind a proxy, in a container or as a service | [deployment](docs/runbooks/deployment.md) |
| connect a provider | [configure a backend](docs/runbooks/configure-a-backend.md) |
| move a bucket to another provider | [move a bucket](docs/runbooks/move-a-bucket.md) |
| know that it is well | [monitoring](docs/runbooks/monitoring.md) |

## What it does not do

- **Resizing, converting, virus scans.** It looks at a file's first bytes to tell its type, and no further.
- **Uploads that go on where they stopped.** A file is sent in one request.
- **People signing in.** Its callers are apps, with API keys. Which of your users may see a file is your app's business: it hands out the links.
- **Limiting how often somebody calls.** That is for the proxy in front.
- **Windows.** Nothing is tested on it.

## More

[ARCHITECTURE.md](ARCHITECTURE.md) says how it is built and [docs/adrs](docs/adrs/README.md) why. [CONTRIBUTING.md](CONTRIBUTING.md) is for changing it, and [SECURITY.md](SECURITY.md) for reporting a hole in it. MIT licence.
