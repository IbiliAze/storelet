# Uploads that do not complete

What to do when a signed upload fails, or files stay behind in the holding area. How such an upload works: [ADR-0005](../adrs/0005-a-signed-upload-lands-in-a-holding-area-and-is-moved-once-checked.md).

There are three steps, and it helps to know which one failed:

1. The app asks for a signed request: `POST /v1/buckets/<bucket>/uploads`.
2. The browser or phone sends the file with it, to the provider. storelet sees nothing of this, except on local disk.
3. The app sends the ticket back: `POST /v1/uploads/complete`. storelet checks the file and moves it into place.

## 1. Starting is refused

| `code` | Means |
|---|---|
| `type_not_allowed` | The bucket does not take that type: see its `allowed_types` |
| `too_large` | Above the bucket's `max_bytes`, or above what the provider takes in one request ([configure-a-backend.md](configure-a-backend.md)). In the second case, send the file through storelet |
| `invalid_expiry` | `expires_in` can be 3600 seconds at most |
| `bucket_not_found`, `forbidden` | The client has no rule for writing there |
| `invalid_media_type`, `empty_file` | `content_type` and `size` are both required |
| `backend_unavailable` | The provider's credential may not sign: see the roles for that under Google and Azure in [configure-a-backend.md](configure-a-backend.md) |

That the file exists already is no reason to refuse here, even with `only_if_new`. It is looked at in step 3.

## 2. Sending is refused

The answer comes from the provider, in its own form.

- **From a page, and the console speaks of CORS:** the provider does not allow the page's site yet. See the provider's part of [configure-a-backend.md](configure-a-backend.md).
- **403 or 400:** the request was not sent as it was given. Method, address, headers and form fields all have to be exactly what step 1 answered. The usual slip is a `Content-Type` that a library sets by itself. A wrong size is refused as well, by the providers that check it.
- **403 after a long time:** the request has expired. It works for 15 minutes unless step 1 asked for longer.

To rule the app out, do all three steps from a terminal:

```sh
storelet upload photo.png <bucket>/check/photo.png
```

## 3. Completing is refused

| `code` | Means | The file |
|---|---|---|
| `upload_missing` | No file has arrived. Step 2 failed, or has not finished, or the bucket was moved to another backend in between. On Cloudinary, with several copies of storelet, it can also be another request for the same upload that is just ahead: complete it again | |
| `size_mismatch` | It is not as large as step 1 said | is deleted |
| `type_mismatch` | Its bytes are not of the type step 1 said | is deleted |
| `type_not_allowed` | Its bytes are of a type the bucket does not take | is deleted |
| `too_large` | It is larger than the bucket's `max_bytes` | is deleted |
| `already_exists` | `only_if_new` was asked for, and another file got there first | is deleted |
| `changed` | It was replaced while it was being checked. Start again | is deleted |
| `ticket_expired` | More than 6 hours have passed since the request ran out | waits for the sweep |
| `invalid_ticket` | The ticket is another client's, was altered, or is older than the signing keys | waits for the sweep |
| `backend_unavailable`, `timeout` | The provider did not answer. Complete it again. Only on Cloudinary can the file be lost by that: if the next answer is `upload_missing`, send it again | waits |

Completing the same ticket twice is safe. The second time answers with the same file, so an app that never saw the first answer can simply ask again. A second file that is sent with the same request changes nothing: it waits for the sweep.

That holds for as long as the first file is at its key. Once it has been replaced or deleted, completing an old ticket can put such a second file there. So an app should throw a ticket away once it has been completed.

## Files left behind

An upload that nobody completes stays in `_pending/`, under the backend's `prefix`, with a name that starts with `storelet-`. No caller can see it, and the sweep leaves everything else there alone. The running server deletes what is older than `sweep_after` (24 hours) when it starts, and then every `sweep_every` (an hour). It logs `swept abandoned uploads` with a count, or `sweep failed` with the reason. A file that cannot be deleted does not keep it from the others.

To do it now, or for a storelet that does not run all the time:

```sh
storelet sweep
storelet sweep --older-than 48h
```

An age below 7 hours is taken at its word, and can delete an upload that somebody is about to complete.

Many files left behind usually mean one thing: an app that sends files and never does step 3. In the log, count the lines with the route `POST /v1/buckets/{bucket}/uploads` against those with `POST /v1/uploads/complete`. The audit log has the client's name under the same `request_id`.
