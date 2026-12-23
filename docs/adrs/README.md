# Architecture decision records

Why storelet is the way it is. Each record is one decision, written so that a change can be checked against it. Start from the [template](0000-template.md) for a new one.

| ADR | Decision | Status |
|---|---|---|
| [0001](0001-adapters-sit-behind-ports-and-a-test-holds-the-boundaries.md) | Adapters sit behind ports, and a test holds the boundaries | Accepted |
| [0002](0002-callers-name-a-bucket-and-config-decides-which-backend-holds-it.md) | Callers name a bucket, and config decides which backend holds it | Accepted |
| [0003](0003-there-is-no-database-what-must-be-remembered-travels-in-sealed-tokens.md) | There is no database: what must be remembered travels in sealed tokens | Accepted |
| [0004](0004-http-described-by-an-openapi-document-is-the-first-interface.md) | HTTP described by an OpenAPI document is the first interface | Accepted |
| [0005](0005-a-signed-upload-lands-in-a-holding-area-and-is-moved-once-checked.md) | A signed upload lands in a holding area and is moved once checked | Accepted |
| [0006](0006-storelet-checks-files-and-never-changes-them.md) | storelet checks files and never changes them | Accepted |
| [0007](0007-callers-sign-in-with-api-keys-and-config-holds-only-their-hashes.md) | Callers sign in with API keys, and config holds only their hashes | Accepted |
| [0008](0008-a-link-is-always-storelets-own-address.md) | A link is always storelet's own address | Accepted |
| [0009](0009-existing-files-are-served-where-they-are-and-a-bucket-moves-by-copying.md) | Existing files are served where they are, and a bucket moves by copying | Accepted |
| [0010](0010-r2-is-a-backend-kind-of-its-own-on-the-s3-code.md) | R2 is a backend kind of its own, on the S3 code | Accepted |
| [0011](0011-a-files-path-is-its-cloudinary-public-id-extension-included.md) | A file's path is its Cloudinary public id, extension included | Accepted, not yet shown on a real account |
| [0012](0012-every-backend-passes-one-suite-on-a-real-server-and-coverage-has-a-floor.md) | Every backend passes one suite on a real server, and coverage has a floor | Accepted |
| [0013](0013-a-release-is-made-from-a-tag-by-ci.md) | A release is made from a tag, by CI | Accepted |
| [0014](0014-telemetry-is-off-until-it-has-an-address-and-never-carries-a-name.md) | Telemetry is off until it has an address, and never carries a name | Accepted |
