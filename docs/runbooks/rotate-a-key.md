# Changing a key

How to change an API key, a signing key or a provider's key without anybody noticing, and what to do first when one has leaked. Why there are these three: [ADR-0007](../adrs/0007-callers-sign-in-with-api-keys-and-config-holds-only-their-hashes.md) and [ADR-0003](../adrs/0003-there-is-no-database-what-must-be-remembered-travels-in-sealed-tokens.md).

Every step that changes the config ends with a restart. With several copies of storelet, restart them one after the other, and finish before the next step.

## A client's API key

1. **Make a new one:**

   ```sh
   storelet keys new
   ```

2. **Add its hash** to the client, beside the old one, and restart:

   ```yaml
   clients:
     - name: billing
       key_hashes: ['sha256:<old>', 'sha256:<new>']
   ```

3. **Give the new key to the client.** Both work.
4. **Take the old hash out** once the client uses the new one, and restart.

The audit log names clients and not keys, so ask whoever runs the client before step 4.

**If it leaked,** do step 4 first: take the hash out and restart. Links that were made with the key go on working, because a link belongs to the client and not to its key. To end those as well, give the client another name in the config. Then look in the audit log for what was done in the client's name.

## The signing key

It seals links, tickets and cursors. Changed carelessly, every link anybody has stops working.

1. **Make a new one:** `openssl rand -base64 32`.
2. **Add it after the old one** in `STORELET_SIGNING_KEYS`, with a comma between them, and restart. All copies can now read what it seals, and none uses it yet. With a single copy, skip this step.
3. **Put it first**, and restart. New links are sealed with it, and old ones still open.
4. **Wait 7 days**, the longest that a link can work.
5. **Take the old one out**, and restart.

**If it leaked,** whoever has it can make links to any file. Replace it with a new one at once and restart. Every link, ticket and listing in progress ends there, and callers have to ask again. Addresses of public files are not sealed, and go on working.

## A provider's key

1. **Make a second key at the provider**, with the same rights ([configure-a-backend.md](configure-a-backend.md)). Azure accounts have two for this purpose.
2. **Put it in place of the old one** in storelet's environment, with its id in the config where there is one.
3. **Check it, then restart:** `storelet config check --connect`.
4. **Wait an hour.** Signed uploads that are under way carry the old key's signature, and work for an hour at most. Redirects last 5 minutes.
5. **Delete the old key** at the provider.

**If it leaked,** do steps 1 to 3 and delete the old key at once. Uploads under way fail and have to be started again. Look at the provider's own access log for what was done with it: storelet never saw it.

## Check it worked

- `storelet config check` counts each client's keys: `client billing: 2 key(s), 1 rule(s)`.
- A request with the old key answers 401 after its hash is gone, and one with the new key does not.
- An old link opens after step 3 of a signing key's change, and answers 404 `invalid_link` after step 5.
