# Configuring a backend

How to connect storelet to each provider with no more access than it needs, let browsers send files straight to it, and check that it works. What a backend is to storelet: [ADR-0002](../adrs/0002-callers-name-a-bucket-and-config-decides-which-backend-holds-it.md).

| `kind` | For | Signed upload, at most | `delivery: redirect` |
|---|---|---|---|
| [`s3`](#amazon-s3-and-servers-like-it) | Amazon S3, and servers that speak its API | 5 GiB | yes |
| [`r2`](#cloudflare-r2) | Cloudflare R2 | 5 GiB | yes |
| [`gcs`](#google-cloud-storage) | Google Cloud Storage | the bucket's `max_bytes` | yes |
| [`azure`](#azure-blob-storage) | Azure Blob Storage | 5,000 MiB | yes |
| [`cloudinary`](#cloudinary) | Cloudinary | 100 MB, or what your plan allows | no |
| [`local`](#local-disk) | a folder on this machine | the bucket's `max_bytes` | no |

Larger files go through storelet, which sends them on in parts. On `s3` and `r2`, a sender of more than 78 GiB must say how large the file is (`Content-Length`), so that the parts can be made large enough.

## For every provider

- **Make a bucket for storelet alone**, or give it a folder of its own with `prefix`. Keep it private at the provider: storelet decides who may read what, public files included.
- **Give the credential that one bucket and nothing else.** It needs to store, read, list and delete files, and nothing about the bucket itself.
- **Keep `prefix` and `path` short.** They count towards a file's name, which can have 1,024 bytes, and at Cloudinary 255 characters. A key that does not fit is refused with `invalid_key`.
- **Secrets are set outside the config file.** For a backend called `main`, `secret_access_key` is `STORELET_BACKENDS__MAIN__SECRET_ACCESS_KEY`, or `secret_access_key_file` names a file that holds it.
- **Every kind but `local` takes `max_attempts`**, 3 unless set: how often a call to the provider is tried.

## Amazon S3, and servers like it

```yaml
backends:
  main: { kind: s3, bucket: <bucket>, region: eu-west-2, access_key_id: <id> }
```

Leave `access_key_id` out where the machine has a role, or AWS's own settings. The policy it needs:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": ["s3:GetObject", "s3:PutObject", "s3:DeleteObject", "s3:AbortMultipartUpload"],
      "Resource": "arn:aws:s3:::<bucket>/*"
    },
    { "Effect": "Allow", "Action": "s3:ListBucket", "Resource": "arn:aws:s3:::<bucket>" }
  ]
}
```

`s3:ListBucket` is not only for listings. Without it, S3 answers 403 for a file that is not there, and storelet has to report that as the backend failing. If the bucket is encrypted with a key of your own, add `kms:GenerateDataKey` and `kms:Decrypt` on that key.

storelet clears away the parts of a streamed upload that fails. If it is killed in the middle of one, they stay, are billed, and no listing shows them. Have S3 clear those away. This command replaces the lifecycle rules that the bucket has:

```sh
aws s3api put-bucket-lifecycle-configuration --bucket <bucket> --lifecycle-configuration \
  '{"Rules":[{"ID":"unfinished-uploads","Status":"Enabled","Filter":{"Prefix":""},"AbortIncompleteMultipartUpload":{"DaysAfterInitiation":1}}]}'
```

If the bucket keeps old versions, files that were deleted from `_pending/` are kept too. Add a rule that ends old versions there.

For browsers that send files themselves:

```sh
aws s3api put-bucket-cors --bucket <bucket> --cors-configuration \
  '{"CORSRules":[{"AllowedOrigins":["https://app.example.com"],"AllowedMethods":["PUT"],"AllowedHeaders":["Content-Type"],"MaxAgeSeconds":3600}]}'
```

**Other servers** need their address, and most need the bucket in the path:

```yaml
backends:
  main:
    kind: s3
    bucket: <bucket>
    region: us-east-1 # most take any
    endpoint: http://storage.internal:9000
    public_endpoint: https://storage.example.com # if callers reach it at another address
    path_style: true
    access_key_id: <id>
```

## Cloudflare R2

```yaml
backends:
  main: { kind: r2, account_id: <account id>, bucket: <bucket>, access_key_id: <id> }
```

1. In the Cloudflare dashboard, open **R2 object storage**, and beside **API Tokens** select **Manage**.
2. Make a token with **Object Read & Write**, applied **to specific buckets only**: this one.
3. The **Access Key ID** goes into the config and the **Secret Access Key** into `STORELET_BACKENDS__MAIN__SECRET_ACCESS_KEY`. The secret is shown once.

A bucket made in a jurisdiction needs `jurisdiction: eu`, `us` or `fedramp` as well. R2 clears unfinished uploads away by itself after seven days.

For browsers that send files themselves, open the bucket's **Settings**, and under **CORS Policy** add:

```json
[{ "AllowedOrigins": ["https://app.example.com"], "AllowedMethods": ["PUT"], "AllowedHeaders": ["Content-Type"], "MaxAgeSeconds": 3600 }]
```

## Google Cloud Storage

```yaml
backends:
  main: { kind: gcs, bucket: <bucket>, credentials_file: /run/secrets/gcs.json }
```

```sh
gcloud iam service-accounts create storelet
gcloud storage buckets add-iam-policy-binding gs://<bucket> \
  --member=serviceAccount:storelet@<project>.iam.gserviceaccount.com --role=roles/storage.objectUser
gcloud iam service-accounts keys create gcs.json --iam-account=storelet@<project>.iam.gserviceaccount.com
```

**On Google's own machines**, leave the credentials out and run the machine as that service account. It then has no private key to sign with, so let it ask Google to sign, by giving it a role on itself:

```sh
gcloud services enable iamcredentials.googleapis.com
gcloud iam service-accounts add-iam-policy-binding storelet@<project>.iam.gserviceaccount.com \
  --member=serviceAccount:storelet@<project>.iam.gserviceaccount.com --role=roles/iam.serviceAccountTokenCreator
```

For browsers that send files themselves, put this in `cors.json`, then run `gcloud storage buckets update gs://<bucket> --cors-file=cors.json`:

```json
[{ "origin": ["https://app.example.com"], "method": ["PUT"], "responseHeader": ["Content-Type", "x-goog-content-length-range"], "maxAgeSeconds": 3600 }]
```

## Azure Blob Storage

```yaml
backends:
  main: { kind: azure, account: <account>, container: <container> }
```

**With an identity**, which is the better way: a managed identity on Azure's own machines, or the variables that Azure's SDKs read (`AZURE_TENANT_ID`, `AZURE_CLIENT_ID`, `AZURE_CLIENT_SECRET`) elsewhere. It needs two roles:

| Role | On | For |
|---|---|---|
| Storage Blob Data Contributor | the container | storing, reading, listing and deleting |
| Storage Blob Delegator | the storage account | signing uploads and links |

**With an account key**, set `STORELET_BACKENDS__MAIN__ACCOUNT_KEY`. It opens everything in the storage account, so give storelet an account of its own.

**Snapshots:** Azure deletes no file that has any. A file that is still waiting to be checked goes with its snapshots, because whoever sends one can make them. A file in its place does not: if you made snapshots of it, storelet answers `backend_unavailable` to a `DELETE` until they are gone.

For browsers that send files themselves:

```sh
az storage cors add --account-name <account> --services b --methods PUT \
  --origins https://app.example.com --allowed-headers 'content-type,x-ms-blob-type' --max-age 3600
```

## Cloudinary

Tested against a fake only, so far: [ADR-0011](../adrs/0011-a-files-path-is-its-cloudinary-public-id-extension-included.md) lists what is still to be seen on a real account. Run `config check --connect` and the live test below before you rely on it.

```yaml
backends:
  main: { kind: cloudinary, cloud_name: <cloud name>, api_key: '<key>' }
```

The API secret goes into `STORELET_BACKENDS__MAIN__API_SECRET`. Accounts in another region set `endpoint`, such as `https://api-eu.cloudinary.com`.

- **For new files, leave `resource_type` and `type` unset.** Files are then kept as they are, and nobody can fetch one from Cloudinary without a signature.
- **Your plan limits how large a file may be.** On a free one, that is 10 MB for `raw` and `image` and 100 MB for `video` ([Cloudinary's table](https://cloudinary.com/pricing/compare-plans)). storelet cannot ask, so set each bucket's `max_bytes` to no more than that. Cloudinary refuses what is larger, and all that storelet can answer then is `backend_unavailable`.
- **Every download goes through storelet.** A bucket here cannot have `delivery: redirect`: [ADR-0011](../adrs/0011-a-files-path-is-its-cloudinary-public-id-extension-included.md) says why.
- **For pictures that are already there**, set `resource_type: image` and the `type` they were uploaded with, which is usually `upload`, and give the bucket their folder as `path`. A picture is found by its public id, which often has no extension: `me`, and not `me.png`. A file of type `upload` can also be fetched from Cloudinary itself by anybody who knows its name.
- **PDF and ZIP files:** free accounts do not deliver them until you allow it, in the console's **Security** settings.
- **Listing is rationed**, to 500 calls an hour on a free plan, each with up to 500 files. storelet lists for `ls`, for the sweep and for `copy`.
- **Now and then, look for `_pending/storelet-` in the other two stores.** A form for a signed upload works for all three of `raw`, `image` and `video`, and storelet looks in one. No bucket serves what somebody sends to the others, but it takes up room until you delete it.

Browsers can send files to Cloudinary from any page, so there is nothing to set.

## Local disk

```yaml
backends:
  disk: { kind: local, root: /var/lib/storelet }
```

- The folder is made if it is not there, readable by storelet alone. What is inside is storelet's own layout: it cannot be pointed at files that you already have, and files copied in by hand are not found.
- One running storelet per folder ([deployment.md](deployment.md), "Several copies").
- A file is checked against its hash whenever all of it is read. If the disk has changed it, the download ends before the last piece, and the log says `the file is damaged`. A part of a file (`Range`) is given out unchecked.
- Files cannot be redirected to, and a signed upload comes to storelet itself. For that to work from a page, list the page's site under `cors_origins`.

## Pages that read files with script

A picture or a film on a page needs nothing. A page that fetches files with script does:

- **From storelet itself:** list the site under `cors_origins`.
- **From a bucket with `delivery: redirect`:** the provider has to allow `GET` from any site, `*`, because after such a redirect a browser no longer says which site it is on.

## Check it

```sh
storelet config check --connect
```

stores, reads, lists and deletes a small file under `_pending/` on every backend, and says `backend main: ok`, or which step failed and what the provider said about it. It makes no signed upload, so try one of those from the real page.

## The whole test on a real account

The suite that defines what a backend does can run against your account. It finds what an emulator cannot, such as signatures that are only nearly right.

1. Make a bucket that nothing else uses. The suite keeps to a folder of its own and empties it, but do not put that to the test.
2. Write a config with that backend. One bucket has to be in it to make it valid. Put the secrets in the environment as usual.
3. In a clone of this repository:

   ```sh
   STORELET_LIVE_CONFIG=$PWD/live.yaml make test-live
   ```

   It takes some minutes, and moves less than 1 GB.
4. If you maintain storelet, record the run: the date in the README's table of backends, and a line in [PLAN-STATUS.md](../PLAN-STATUS.md).

## When it does not work

The answers to callers never say what a provider said. The log does, in the line `request failed` with the same `request_id`.

| What you see | Usually |
|---|---|
| `put: … AccessDenied` or a 403 | The credential may not write there, or it is for another bucket |
| `list: …` alone fails | The right to list is missing |
| A missing file answers `backend_unavailable` | On S3, `s3:ListBucket` is missing |
| `NoSuchBucket`, or a 404 for the bucket | The bucket's name, region or `jurisdiction`; for other S3 servers, `path_style` |
| Signed uploads are refused with a 403 | The clock of the machine that storelet runs on is wrong, or the sender changed `Content-Type` |
| Uploads work with `curl` and not from a page | The provider's CORS rule: the site must be spelled exactly, with `https://` and no path |
| Starting a signed upload answers `backend_unavailable` | The credential may not sign: the role for that is missing, under Google or Azure |
| Completing one answers `backend_unavailable` | The credential may write and not read |
| `what came is not the file` | Something between storelet and an S3 server changes files on their way, such as a proxy that compresses. Set `endpoint` to the server itself |
