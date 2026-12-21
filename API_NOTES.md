# Paprika 4 sync observations

Investigated on macOS, Paprika Recipe Manager **4.0.29 (79)**,
bundle `com.hindsightlabs.paprika.mac.v3`. The old bundle ID is misleading.
This is an unofficial interoperability record, not a published API contract.

## Evidence

* Installed [REA 7.2.0](https://github.com/morluto/rea/blob/main/docs/getting-started/installation.md)
  via the documented global `npm install --global rea-agents` CLI route
  (Node 24.22.1 via Volta). Used `rea inspect-file-strings` on the arm64
  slice of `Contents/Frameworks/Paprika.framework/Versions/A/Paprika`.
  Examples: `sync/categories/` at file offset 30672176,
  `sync/recipes/cookbooks/` at 30672240, production socket at 30475216.
  Cross-checked `nm`/`swift-demangle` symbols and ARM64 instructions
  (Capstone). Short Swift strings are often inline constants. Addresses
  below are image-relative for this build only.
* Observed the running Mac app's CFNetwork traffic with macOS unified logs
  and Instruments Network. CFNetwork showed HTTP 200 sync traffic, repeated
  groups of small responses and larger image transfers. The initial attached
  HAR exports were empty; traffic sizes alone do not establish URL paths.
  Repeated Sync Now runs produced the same sequence of index requests.
  Cross-checked app code against direct authenticated HTTPS requests and
  read-only Core Data queries. All cloud `(uid,hash)` pairs matched `ZRECIPE`,
  including Trash. Photo and category counts matched the local database.
  `ZSYNCSTATUS` revisions for recipes, photos, categories and cookbooks
  matched cloud status.
* No MITM proxy, custom trust roots, TLS overrides or pinning workarounds.
  The linked Alamofire library includes generic pinning evaluators and
  error strings; those are not evidence that the sync client enables them.
  Some independent connections reset during handshake, before receiving
  a certificate; successful HTTPS connections verified normally.

## Requests

Production base **`https://www.paprikaapp.com/api/v3/`**. JSON responses
wrap data in `result`; check HTTP status and application errors. Keep
trailing slashes. Do not log bearer headers or signed photo URLs.

* `ApiClient.Version.rawValue` (0x1604c4) maps 0 to `v1` and 1 to `v3`;
  initializer sets 1 (0x160a64), `apiUrl` reads it at 0x1608c8.
  `login` (0x162c44) builds `account/login/`, `email`, `password`,
  `install_uid`, optional `app_transaction` and `jws`; its HTTP helper uses
  Alamofire POST and URLEncoding (0x16dd2c, 0x16dd6c). Expected form login
  response: `result.token`. Login is based on static analysis, not a
  captured password exchange. Existing **`Authorization: Bearer <token>`**
  works on v3. No sign-out or account changes were needed.
* `GET sync/status/` (0x16120c) returns per-entity revision numbers.
  `GET sync/recipes/` (0x161118) is a complete list of `uid,hash` pairs,
  not full recipes. Treat IDs as opaque: observed lengths 36, 58 and 59.
  `GET sync/recipe/{uid}/` (0x161178) gives a full record. `created` is
  `YYYY-MM-DD HH:MM:SS`, `categories` contains UIDs, flags are booleans,
  missing fields can be null. Includes `nutrition`, `metadata_version`,
  minute and serving range fields, `cookbook_uid`, photo fields and `hash`.
* `GET sync/categories/` (0x160f94) returns `uid,name,order_flag,parent_uid,
  cookbook_uid`. `GET sync/cookbooks/` returns books including `is_default`;
  `GET sync/recipes/cookbooks/` is a separate mapping. `getCookbooks`
  (0x160f34) and `getRecipeCookbooks` (0x16114c) both return arrays of
  dictionaries. The observed default-only library had an empty mapping
  and null `cookbook_uid` on recipes. There was no separate membership
  revision in `sync/status/`. Recheck both alongside recipes and cookbooks.
  The snapshot indexes membership rows by `recipe_uid` (or `uid`) and
  `cookbook_uid`, falling back to the recipe and then to the default book.
  Nonempty mappings are covered by fixtures, not a captured multi-book sync.
  Backups retain the raw arrays from the same snapshot.
* `GET sync/photos/` (0x16123c) returns **metadata**: `uid, recipe_uid,
  filename, order_flag, name, hash`. `GET sync/photo/{photo_uid}/`
  (0x16d1b8) returns `photo_url`. The recipe record also has a `photo_url`
  for its main image. These can have identical content or be distinct.
  Download both, deduplicating by content. The observed links were signed
  `http://s3.amazonaws.com/...` URLs. HTTPS with the same path/query worked;
  don't send Paprika credentials to S3. Sample image SHA-256 matched the
  respective metadata hash. A recipe can have a main image without a
  gallery entry, or a gallery with no copy of its main image. The Mac Photos
  directory may contain only a subset of the originals. `image_url` is
  external source metadata.
  **Cloud anomaly:** a main image returned HTTP 200, `image/jpeg`,
  `Content-Length: 0` and the empty-object ETag on S3. The Mac had an intact
  copy matching the advertised SHA-256 exactly. This is why the service
  checks the digest and can reuse verified image bytes from a synced device.
  `update(photo:upload:)` (0x161d18) constructs `sync/photo/{uid}/` with
  `data` and optional `photo_upload`; photo writes were not exercised.

## Changes and propagation

### Categories (Mac 4.0.29, static evidence)

`ApiClient.update(categories:)` (0x161464) loads `sync/categories/` at
0x16147c and calls the collection uploader at 0x173870. The serializer
at 0x173a88 maps each entity to JSON, appends to an array, then calls
`dataWithJSONObject` (0x173bb4) and `Data.gzipped()` (0x173bfc).
The form builder (0x17c868) appends `data` with filename `file` and
MIME type `application/octet-stream`. The uploader calls Alamofire's
`HTTPMethod.post` at 0x1740b0. Use **POST `sync/categories/`**, sending
only the changed categories, never the entire tree.

`RecipeCategory.json` (0x3ffe88) serializes an active category's `uid`,
`order_flag`, `name`, `parent_uid` and `cookbook_uid`, with a separate
deleted branch. The default cookbook is represented by null. Preserve
parent, order and cookbook on rename. Confirm with `GET sync/categories/`
by UID, then notify. `RecipeCategory.deleteEntity` (0x40017c) enumerates
subcategories and sets each surviving child's parent to nil (0x4003d0).
Send those moves with the category tombstone, without rewriting recipes.
The built-in views in the [guide](https://www.paprikaapp.com/help/v4/mac/categories/)
are not editable category records.

### Meal planning and menus (Mac 4.0.29)

`sync/status/` has separate `mealtypes`, `meals`, `menus`, `menuitems`
revisions. Live GETs returned arrays at all four `sync/{collection}/` paths.
The arm64 `ApiClient` GET and update methods construct these paths inline
(respectively 0x160fc0/0x1614c4, 0x160ff4/0x161500, 0x1610b4/0x16160c,
0x1610e4/0x161644). Updates use the same gzip multipart array POST as
categories. Each serializer writes `uid` and a `deleted` boolean from
sync status, then fields for active records. Use `{uid,deleted:true}` for
removals; confirm absence or tombstone on read-back. No HTTP DELETE.

* `Meal.json` (0x4ff05c): `uid, order_flag, name, date, type, type_uid,
  recipe_uid, is_ingredient, scale`. Cloud dates were `YYYY-MM-DD 00:00:00`
  with no zone. The date matched local midnight on the Mac on both sides
  of seasonal clock changes. Preserve the calendar day, not the instant.
  A recipe link has a name too; a null link distinguishes a note or ingredient.
  Scale is a nullable string, not a JSON number. `Meal.isScaled` (0x4f165c)
  compares fractions; the recipe data also uses numerator/denominator strings.
* `MealType.json` (0x1d84a0): `uid, order_flag, name, color, export_all_day,
  export_time, original_type`. Colors are `#RRGGBB`; times are seconds
  since midnight. `MealManager.getOriginalType` (0x4084d4) uses 3 when
  the type lacks an original number. `canBeDeleted` (0x1d83a0) protects
  the original types, including the standard breakfast UID for zero.
  A live custom type POST with null `original_type` read back as **0**.
  Send zero explicitly for new custom types. Resolve via `type_uid`, not
  the ambiguous integer; protect the built-in zero type on deletion.
* `Menu.json` (0x361174): `uid, order_flag, name, notes, days`.
  `MenuItem.json` (0x4f194c): `uid, name, order_flag, day, menu_uid,
  recipe_uid, type_uid, is_ingredient, scale`. `dayTitle` (0x4f1514)
  formats the stored integer directly, consistent with [Day 1 in the
  guide](https://www.paprikaapp.com/help/v4/mac/menus/). Menu items may
  need a type choice when scheduling. No menu rows were present in the
  initial GET. Save a parent before its items and remove items first.
  These are separate requests, not a cloud transaction.

### Main recipe image (Mac 4.0.29, static evidence)

`Recipe.generateThumbnailFilename` (0x59661c) creates a UUID-based `.jpg`.
`Recipe.setThumbnailProperties(data:writtenFilename:)` (0x59944c)
sets `photo`, calls `Data.sha256` (0x5dce54) at 0x5994a0, and sets
`photoHash` at 0x59954c. Observed main-image hashes were uppercase hex.
`Recipe.json` reads `photo`, `photoLarge` and `photoHash` at 0x594cec,
0x594d58 and 0x594dd0. `photo_large` can refer to a gallery filename.

For the main image, use **POST `sync/recipe/{uid}/`**, not the gallery
endpoint. The form builder at 0x161c60 appends the normal gzip `data`
part, then conditionally appends the thumbnail file with field name
`photo_upload` (inline Swift string at 0x161ce8–0x161d08). The image
part contains raw JPEG bytes. Hash those exact bytes, not the base64
text or multipart envelope. The recipe's revision hash is independent.

### Recipe edits, Trash and restoration

* `ApiClient.update(recipe:thumbUrl:)` (0x1616d8) calls `Recipe.json`
  (0x59406c), serializes and gzips (0x1618d4), builds `sync/recipe/{uid}/`
  and posts multipart/form-data: `data` file named `file`, content type
  `application/octet-stream`, optional `photo_upload` for a new image.
  Use the same request for creation and replacement. For a partial edit,
  fetch fresh, preserve unknown metadata, remove transient `photo_url`,
  and change the revision hash. `Recipe.hashAndSave()` calls a helper at
  0x349520 that formats eight random bytes as `%016llX` and sets `modified`;
  older stored hashes here are 64 hex digits. Treat the hash as a change
  marker, not a digest clients need to reproduce.
* `Recipe.json` has distinct paths for a `deleted` tombstone (0x5942ac)
  and a normal record with `in_trash` (0x594cd8). The latter remains
  readable in the cloud index and has `ZINTRASH=1` locally. Use the latter
  only. Restoration uses the same recipe POST with `in_trash=false` and
  a new revision after confirming a fresh, non-deleted Trash record.
  Do not issue HTTP DELETE, purge, or delete photo records.
* `ApiClient.postNotify()` (0x16288c) invokes POST `sync/notify/` with
  nil parameters after changes. Other clients check revisions and fetch
  changed hashes. `SyncManager` also has a socket and a periodic timer;
  the presence of a socket URL doesn't establish delivery to every device.
  An offline app may need Sync Now when it reconnects.

Compared with [paprika-3-mcp's client](https://github.com/soggycactus/paprika-3-mcp/blob/main/internal/paprika/client.go):
it uses `/api/v1/account/login` and `/api/v2/sync/...` on the bare domain,
and computes a sorted-JSON digest. The observed v4 build has a v3 client,
additional cookbook and structured nutrition fields, and a separate photo
index. The multipart recipe and notify pattern is similar.

## Live validation

The original eight tools succeeded through MCP Inspector over Streamable HTTP on
Debian 12 under systemd. Tools reported loading until the initial sync
completed. A warm startup rechecked the cloud manifest before serving data.

Before testing writes, the backup was verified against the Mac's complete
`(uid,hash)` set. Every main and gallery image reference resolved to a
checksum-verified file, including images recovered from the Mac.

Testing created one `MCP TEST` recipe, edited its notes, reset its rating
to zero and moved it to Trash. Each change used a fresh 16-digit uppercase
hex marker, confirmed by GET, followed by an empty POST to `sync/notify/`.
The recipes revision advanced once per change. Without manual sync the Mac
made three successful HTTP requests consistent with status → recipe manifest
→ single recipe. Read-only database checks confirmed the new UID, partial
edit and finally `ZINTRASH=1`, `ZISSYNCED=1`. The cloud detail remained
readable with `in_trash=true`; search hid it. All pre-existing cloud hashes
matched the backup after the test.

After the recipe extensions, Inspector discovered 14 tools. With a new
verified backup, a new `MCP TEST` UID was used for combined search filters,
two distinct base64 PNG inputs (add and replace the main image), Trash,
restore, and a final move to Trash. The Mac automatically downloaded both
JPEG versions. For each, the SHA-256 hashes of the cloud download and
the Mac file matched `photo_hash`. Both the Mac and the cloud reflected
the Trash transitions. Pre-existing recipe hashes and category records
matched the pre-test backup. URL input validation was fixture-tested.

The category and planner extension brought the total to 51 tools. A fresh
format 2 archive was verified before live writes. Dedicated `MCP TEST`
records were tracked by their new UIDs. A parent and child category
were created, the child was renamed and moved out and back, and deletion of the
parent left the child at the root in both Cloud and the Mac database.
Custom meal types, note and ingredient entries, rescheduling, ordering,
individual and range copies, menu application, duplication, and saving
a range as a menu were exercised over Streamable HTTP. Day numbers, entry
kinds, type links and dates matched on the Mac. A clear preview was
checked against the exact test UIDs before submission. Recipe assignment
changes and linked-recipe scaling were tested with fixtures.
After cleanup, all original recipe UID/hash pairs, category records and
four planner collections matched the verified archive. The Mac's UID sets
also matched.

Some live POSTs timed out. Check the saved records before retrying;
notification failure is separate from write confirmation. In one
save-as-menu run the item POST and immediate GET agreed, but after a
notification timeout the items disappeared from Cloud while the menu
remained. The cause is unknown. A separate run synced the menu and both
items to the Mac. For writes spanning both collections, recheck both
after notification, too. A fixture simulates disappearing items. Even
successful read-backs cannot guarantee against later changes by another
client.
