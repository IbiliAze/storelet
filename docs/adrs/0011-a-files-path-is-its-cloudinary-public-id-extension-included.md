# ADR-0011: A file's path is its Cloudinary public id, extension included

- **Status:** Accepted. Shown against a fake only; see "Not shown on a real account".
- **Date:** 2026-12-23
- **Plan references:** "Details that are easy to get wrong", Cloudinary

## Context

Cloudinary is an image host and not an object store. A file there has a resource type (`raw`, `image` or `video`), a delivery type and a public id. For pictures the extension is usually left out of the id. There are no conditional requests, there is no field for our own metadata that comes back with every answer, and the API that describes files allows only some hundreds of calls an hour.

Nor is it clear what a signature is good for. It is over a request's parameters, and what is signed does not name the call. The reference does not say that a signature made for one call is refused by another. So storelet assumes the worst: whoever holds one for storing or reading a file might delete that file with it.

## Decision

- **The public id is the whole path, extension included**, so `a.png` and `a.jpg` are two files. It can have 255 characters, the backend's prefix and the bucket's folder among them.
- **A backend keeps to one resource type and one delivery type.** `resource_type` is `raw` unless set: that store takes any file and leaves it alone. `image` and `video` are for files that are already there. `type` is `authenticated` unless set, so nobody can fetch a file without a signature.
- **storelet's own facts are tags**, `storelet-type=`, `storelet-marker=` and `storelet-encoding=`, because tags are in every answer.
- **The etag is the asset's id, its version and its size.** The version is the time of the upload.
- **A file is described with `explicit`**, a call of the Upload API, which has no hourly limit. Only a listing uses the Admin API.
- **Downloads use the signed `download` address**, which expires, and storelet fetches them itself.
- **A bucket on Cloudinary cannot redirect.** Its readers would be given a signature for the file's real name. The start is refused.
- **A checked upload is moved in two steps.** `rename` takes no condition: it moves whatever has the name by then. So the upload first gets a random name in the holding area, which nobody is told. If what is there now is not the asset that was checked, it goes no further, and the caller hears `changed`. If it is, it gets its key. The signed request also says `overwrite=false`, so there is never a second file while the first one waits.
- **Whoever asks about an upload that is between two names waits, and looks again**, within one storelet. The answer would otherwise be that it is missing, also when the move failed and the file is back.
- **A `rename` that seems to fail is not taken at its word.** Its answer can be lost after the file has moved, and a second attempt then finds nothing to move. So the adapter looks whether the asset is where it should be by now.
- **A file that has lost its tags on the way gets them again.** The reference says that a file which replaces another may lose them, depending on the account, and does not say whether that goes for `rename`.
- **A signed upload is 100 MB at most.** More would have to be sent in parts, which one signed request cannot do. Files sent through storelet go in parts of 8 MiB.
- **The client is written by hand.** It is six calls and one signature that has to be right.

## Not shown on a real account

There is no emulator for Cloudinary. The suite runs against a fake in `fake_test.go`, written from the reference. Where the reference is silent, the fake assumes, and `make test-live` is what would settle it:

- `explicit` and `rename` leave the version alone, and every answer about a file has its `asset_id`, and the tags that it has from then on;
- a missing file is a 404, and `rename` onto a taken name says that it already exists;
- an upload with `overwrite=false` onto a taken name says `existing`, for raw files too;
- `download` works for raw files without a `format`. If it does not honour `Range`, the adapter copes.

The suite does not ask whether a signature is good for more than one call. That takes one request by hand, on an account that holds nothing else. Start a signed upload, send the file, and then send the same fields without the file to `https://api.cloudinary.com/v1_1/<cloud name>/raw/destroy`. `{"result":"ok"}` means that it is. If the request is refused, buckets on Cloudinary could be allowed to redirect. The move would still need its two steps, because a second file can arrive while two requests complete the first.

## Consequences

**Positive**

- A key maps to one id and back, with no table between them.
- Every download needs a call that Cloudinary does not ration.
- No signature that leaves storelet is for a file that is in its place.

**Negative / trade-offs**

- Every download from Cloudinary goes through storelet.
- **Two copies of storelet do not wait for each other,** as the requests within one do. If both complete the same upload at the same moment, one can be told `upload_missing` although the other succeeds. Completing it again gives the file.
- If storelet or Cloudinary fails between the two steps, and the file cannot be put back, completing the upload again says `upload_missing`, and the file has to be sent again. The sweep deletes what is left.
- `resource_type` is not part of what is signed. A form made for one of Cloudinary's three stores works for the other two as well. What is sent there stays under `_pending/`: no bucket serves it, and no sweep finds it.
- How large a file may be depends on the account's plan, starting at 10 MB for `raw`, and no call tells storelet the limit. The operator has to set `max_bytes` to fit.
- Listing is rationed: 500 Admin API calls an hour on a free plan, with 500 files to a call. Copying a large bucket away from Cloudinary has to fit in that.
- The reference does not say whether a file that is replaced keeps its asset id. If it does, two versions of the same size that were stored in the same second have the same etag.
- A folder that holds both pictures and films needs two backends.

## Alternatives considered

- **Choosing the resource type by the extension.** A key without one would have no home, and a `.png` that Cloudinary could not read as a picture would be refused.
- **Cloudinary's Go SDK.** It covers transformations, which we do not use, and hides the answers that this adapter depends on.
- **Redirecting to Cloudinary's delivery addresses.** A file of type `upload` has one that needs no signature. That would do for public buckets, and can be added when somebody needs it.

## How it shows up in the code

- `internal/adapters/driven/cloudinary/`: `cloudinary.go`, with the move in `Promote`; `moves.go`, by which requests wait for a move; and `api.go` for requests and signatures.
- `cloudinary_test.go`: `TestConformance` runs with a fake that honours `Range`, and with one that does not and takes the tags from a file that replaces another; `TestOnlyTheFileThatWasCheckedIsMoved`, `TestAnUploadIsNotLostOnItsWay`, `TestALostAnswerDoesNotStopAMove`, `TestAFileOnItsWayIsNotMissing`, `TestAFileThatIsPutBackIsNotMissing`, `TestItHandsOutNoLinks`, `TestSignedRequests`, `TestOddTypesAndEncodings`, `TestErrorsHoldNoSignatures`.
