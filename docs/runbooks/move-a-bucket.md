# Moving a bucket to another backend

How to move a bucket's files to another provider, or to another place at the same one, while every address that apps have saved goes on working. Why it is done by copying: [ADR-0009](../adrs/0009-existing-files-are-served-where-they-are-and-a-bucket-moves-by-copying.md).

storelet is stopped between the last copy and the switch. That takes as long as listing the bucket and copying the last few files. A bucket that nobody writes to, or deletes from, needs no more than a restart.

## Before you start

- Both backends are in the config that you run these commands with, and `storelet config check --connect` says `ok` for both. Adding the new one to the running server's config can wait until the switch.
- Files go through the machine that runs `copy`, and come back again to be checked. Run it somewhere close to both providers, and expect to pay the old one for the download.
- The new place, `<prefix>/<bucket's path>/` on the new backend, should be empty. What is there already would turn up in the bucket after the switch, and a file with the same name as one of the bucket's is overwritten.
- A file's type and its encoding go with it. Everything else that the old provider knows about it stays behind: headers such as `Cache-Control`, tags, storage class, old versions.
- `copy` leaves the old files alone. Keep them until you are sure.

## 1. Copy while everything runs

```sh
storelet copy receipts --to cloud
```

```
18204 copied (61.3 GiB), 0 already there
```

It can be stopped with Ctrl-C and started again at any point. What is there already is not copied twice, and a copy that it had no time to check is taken away again. Only if it was killed outright, or the machine went down, may the newest file at the new place be one that was not checked: delete that one there before you copy again.

Files that are deleted while it runs are left out. Add `-v` to see every file. If it says that some were skipped, those have names that storelet could not serve anyway.

Two kinds of file it cannot copy. It names each, copies all the others, and then ends with `the copy is not complete`:

| It says | It means | Do this |
|---|---|---|
| `unreadable` | Reading the file broke off, or it is on local disk and no longer what was stored | Copy again. If it says so again, the file is damaged: store it again, or delete it |
| `too long` | Its name is longer than the new backend takes: 255 characters at Cloudinary and 1,024 elsewhere, with `prefix` and `path` counted in | Shorten the new backend's `prefix`, or store the file under a shorter key and delete the old one |

Then copy again.

If a copy does not match its original, or cannot be read back, it is deleted and the command stops with an error. Run it again.

## 2. Stop storelet, and copy the last of it

```sh
systemctl stop storelet        # or however you run it, all copies of it
storelet copy receipts --to cloud -v 2>&1 | grep -v '^unchanged'
```

Now nothing can change under the copy. Look at the last lines:

```
copied      u/42/may.pdf
extra       u/17/april.pdf
1 copied (84.1 KiB), 18203 already there
1 on cloud that receipts does not have, and will have once it is switched there: -v names them
```

The `extra` files are on the new backend and not in the bucket. Usually they were deleted from the bucket after the first copy. They would come back with the switch, so delete them there now, with the provider's own tools: they are at `<prefix>/<bucket's path>/<key>`. If the new place was not empty when you began, look at them first, because they can be somebody else's.

## 3. Switch

In the config, change the bucket's `backend`:

```yaml
buckets:
  receipts:
    backend: cloud # was: disk
```

Leave everything else about the bucket as it is, `path` above all: that is where the files were copied to. The one exception is `delivery: redirect`, which local disk and Cloudinary cannot do: there it has to be `stream`. Keep the old backend in the config until step 5.

```sh
storelet config check --connect && systemctl start storelet
```

## 4. Check

```sh
storelet ls receipts | wc -l
storelet get receipts/<a key> - | cmp - <a file you know>
```

Then open an address that an app has saved from before.

A signed upload that was started before the stop and not completed answers `upload_missing` now, because its file went to the old backend. The app starts it again.

## 5. Tidy up

After some days, delete the bucket's folder at the old provider with its own tools, and take the old backend out of the config if no bucket uses it. Until then, going back is steps 1 to 4 with the two backends swapped. That copies every file, and not only what was written since.

## When something is wrong

| It says | It means |
|---|---|
| `there is no backend "…"` | `--to` takes the backend's name in the config, and not its kind |
| `is already on backend` | The config you are using has been switched already |
| `the copy would go to …, which has files of bucket "…"` | Another bucket in the config is there. Give the new backend a `prefix` of its own |
| `the copy is not complete` | Files were left out. The lines before it name them, and step 1 says what to do |
| `the copy is not the same as the source` | What came back was not what was sent, and the copy was deleted. Run it again. If the same file fails twice, look at the provider's status page |
| `a copy that was not checked may be on the other side` | The copy could not be checked, and then not deleted either. Delete that file at the new place before you copy again, which would take it for a good one |
| `404` for files that were copied | The bucket's `path` differs from the one it was copied with |
