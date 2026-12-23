# Running storelet

This covers running `storelet serve` for others to use: what it needs, how to start it, what to put in front of it, and how to change it later. It is shaped this way because storelet keeps no state of its own ([ADR-0003](../adrs/0003-there-is-no-database-what-must-be-remembered-travels-in-sealed-tokens.md)): a config file and a few secrets are all there is to look after.

To only try it out, follow the README instead.

## 1. Get the program

| Way | Command |
|---|---|
| Container | `docker pull ghcr.io/ibiliaze/storelet:<version>` |
| Homebrew, macOS | `brew install --cask ibiliaze/tap/storelet` |
| Archive | from the [releases page](https://github.com/IbiliAze/storelet/releases), for Linux and macOS |
| Go | `go install -tags disable_grpc_modules github.com/IbiliAze/storelet/cmd/storelet@<version>` |
| From a clone | `make build`, or `make image` for a container called `storelet:dev` |

Check that an archive or an image was built by this repository's CI, and from which commit:

```sh
gh attestation verify --owner IbiliAze storelet_<version>_linux_amd64.tar.gz
gh attestation verify --owner IbiliAze oci://ghcr.io/ibiliaze/storelet:<version>
```

## 2. Write the config

Start from the file in [examples/](../../examples) for your provider. Every setting, with its default, is described in [internal/config/config.go](../../internal/config/config.go), and each backend's own settings are in [configure-a-backend.md](configure-a-backend.md).

- `public_url` is the address callers use, with `https://`. Every link is made from it.
- For each client, `storelet keys new` makes an API key and its hash. The key goes to the client, and the hash into the config.
- The config holds no secrets, so keep it in version control.

A setting can also come from the environment, which wins over the file: `STORELET_LOG_LEVEL` is `log_level`, and `STORELET_BACKENDS__MAIN__BUCKET` is `backends.main.bucket`.

## 3. Give it the secrets

| Variable | Holds |
|---|---|
| `STORELET_SIGNING_KEYS` | 32 characters or more: `openssl rand -base64 32` makes a good one |
| `STORELET_BACKENDS__<NAME>__SECRET_ACCESS_KEY` | for `s3` and `r2` |
| `STORELET_BACKENDS__<NAME>__CREDENTIALS` | for `gcs`: the whole key file |
| `STORELET_BACKENDS__<NAME>__ACCOUNT_KEY` | for `azure` |
| `STORELET_BACKENDS__<NAME>__API_SECRET` | for `cloudinary` |

Where secrets come as files, name the file in the config instead, by adding `_file` to the setting: `signing_keys_file: /run/secrets/signing-keys`. Google's key file has many lines, which an env file cannot hold, so `credentials_file` is the way for `gcs`.

Then, on any machine that has the config and the secrets:

```sh
storelet config check --connect --config storelet.yaml
```

It lists the buckets and clients, and stores, reads, lists and deletes a small file on every backend. Go no further until every backend says `ok`.

## 4. Start it

### A container

```sh
docker run -d --name storelet --restart unless-stopped \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  --stop-timeout 45 \
  -p 127.0.0.1:8080:8080 \
  -v /etc/storelet/storelet.yaml:/etc/storelet/storelet.yaml:ro \
  --env-file /etc/storelet/secrets.env \
  ghcr.io/ibiliaze/storelet:<version>
```

- The program runs as user 65532, which must be able to read the config and any secret files.
- There is no shell in the image, so there is no health check inside it. Have the platform ask `/healthz` and `/readyz`.
- For a `local` backend, make a folder for it (`install -d -o 65532 -g 65532 -m 700 /srv/storelet`), mount it with `-v /srv/storelet:/var/lib/storelet`, and set `root: /var/lib/storelet`. If you started from `examples/local.yaml`, set `listen: ':8080'` too: that file listens on 127.0.0.1, which nobody outside the container can reach.

### A service under systemd

```ini
[Unit]
Description=storelet
Wants=network-online.target
After=network-online.target

[Service]
ExecStart=/usr/local/bin/storelet serve --config /etc/storelet/storelet.yaml
EnvironmentFile=/etc/storelet/secrets.env
DynamicUser=yes
StateDirectory=storelet
Restart=on-failure
TimeoutStopSec=45
NoNewPrivileges=yes
PrivateTmp=yes
ProtectHome=yes
ProtectSystem=strict

[Install]
WantedBy=multi-user.target
```

`secrets.env` can belong to root with mode 600, because systemd reads it before it gives up root. A `local` backend's `root` is then `/var/lib/storelet`.

### Kubernetes

A plain Deployment does. The parts that matter in the pod:

```yaml
terminationGracePeriodSeconds: 45
containers:
  - name: storelet
    image: ghcr.io/ibiliaze/storelet:<version>
    ports: [{ containerPort: 8080 }]
    envFrom: [{ secretRef: { name: storelet } }]
    volumeMounts: [{ name: config, mountPath: /etc/storelet, readOnly: true }]
    readinessProbe: { httpGet: { path: /readyz, port: 8080 } }
    livenessProbe: { httpGet: { path: /healthz, port: 8080 } }
    securityContext:
      runAsNonRoot: true
      readOnlyRootFilesystem: true
      allowPrivilegeEscalation: false
      capabilities: { drop: [ALL] }
```

Set `shutdown_delay: 5s` in the config, so that a stopping pod goes on answering while the Service forgets about it. The Service may be called `storelet`: the variables that Kubernetes then puts into every pod are not taken for settings.

## 5. Put a proxy in front

storelet speaks plain HTTP. A proxy such as Caddy, nginx or your platform's load balancer adds TLS. It has to let files through as they are:

| The proxy must | Or else |
|---|---|
| let bodies as large as your largest `max_bytes` through | uploads end with the proxy's own 413 |
| pass bodies on as they arrive, both ways | it stores every upload on its own disk before storelet sees a byte |
| wait 5 minutes for an answer | a large file is cut off while the provider copies it |
| leave `/v1/transfers/` out of its access log | the log fills with working links to private files |

With Caddy, the first three are how it works already:

```caddyfile
media.example.com {
	reverse_proxy 127.0.0.1:8080
}
```

It writes no access log until you add one. When you do, leave `/v1/transfers/*` out of it.

With nginx:

```nginx
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    client_max_body_size 0;
    proxy_request_buffering off;
    proxy_buffering off;
    proxy_read_timeout 300s;
}
location /v1/transfers/ {
    access_log off;
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    client_max_body_size 0;
    proxy_request_buffering off;
    proxy_buffering off;
    proxy_read_timeout 300s;
}
```

If a CDN stands in front as well, look up the largest request body it takes. Signed uploads go around it to the provider, except on local disk.

This is also the place to limit how often one address may call. storelet does not.

## 6. Check that it works

```sh
curl -fsS https://media.example.com/readyz
export STORELET_URL=https://media.example.com STORELET_API_KEY=<a client's key>
storelet put photo.png <bucket>/check/photo.png
storelet get <bucket>/check/photo.png - | cmp - photo.png && echo same
curl -fsSL -o /dev/null -w '%{http_code}\n' "$(storelet link <bucket>/check/photo.png)"
storelet rm <bucket>/check/photo.png
```

`get` says `same`, and the link answers `200`. If browsers send files straight to the provider, try that from the real page too: it needs the provider's consent ([configure-a-backend.md](configure-a-backend.md)).

## Several copies

Run as many as you like behind one address, with the same config and the same signing keys. They share nothing else. Each sweeps abandoned uploads, which does no harm.

A `local` backend is the exception. Its files are on one machine's disk, so run one copy, or use another kind of backend.

## Size

- A file is never held whole. An upload that streams through storelet to a provider holds up to 32 MiB in memory, a download a small buffer. Signed uploads and `delivery: redirect` keep the bytes away from storelet altogether.
- Give a container 256 MiB and add 32 MiB for every upload you expect at one time. On `s3` and `r2`, a file of more than 78 GiB takes more.

## Changing the config, upgrading, going back

There is no reload: put the new config or version in place and restart. Run `storelet config check` with the new version first. A mistake stops the start and names the setting.

On being told to stop (SIGTERM), storelet answers `/readyz` with 503 and goes on working for `shutdown_delay`. Then it takes no new connections and gives transfers `shutdown_timeout` (30 seconds) to finish. Give the platform a stop time of both together and 10 seconds more, as above.

Going back to an older version is the same thing the other way round. Nothing on the provider's side needs undoing. Read [CHANGELOG.md](../../CHANGELOG.md) before a new major version, or a new minor one before 1.0.

## Backups

The config belongs in version control and the secrets wherever you keep secrets. The files are the provider's: its versioning or replication is their backup.

For a `local` backend, back up the whole of `root` from a snapshot of the disk, or with storelet stopped. A copy made file by file while storelet is writing can catch a description without its file.

## When it does not start

storelet prints a line for each mistake, with the setting's or the variable's name, and exits with 1. It opens the backends only when the rest of the file makes sense, so there can be a second round. `storelet config check` goes through the same steps without starting anything.

| It says | Do this |
|---|---|
| `there is no setting …` | Fix the spelling: the line lists the settings there are. For a variable, two underscores go one step down |
| `… is a secret and must not be in this file` | Move it to the variable that the line names, or to a file |
| `there is no backend "…" in the config` | A secret is set for a backend that has gone, or been renamed |
| `buckets "…" and "…" overlap` | Two buckets would hold the same files: give one another `path` |
| `address already in use` | Something else has the port: change `listen` |
| Nothing: it logs `listening`, and no request arrives | `listen` names 127.0.0.1, which only the same machine or container can reach. `':8080'` is every address |
