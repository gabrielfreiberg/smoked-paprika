# Smoked Paprika

A single-account MCP server for Paprika Recipe Manager 4. It exposes **51 tools** for recipes, categories, meal planning and reusable menus over **Streamable HTTP** at `/mcp`, directly from a Go binary. The Linux build needs neither a running Mac nor Paprika installed on the server.

> [!WARNING]
> **Smoked Paprika is an unofficial project.** It is not affiliated with, endorsed by, or supported by Hindsight Labs LLC, the maker of Paprika.
>
> This server connects directly to Paprika Cloud. [Paprika’s Terms of Use, §4](https://www.paprikaapp.com/terms/) prohibit third-party access to the sync service. Using this server, even for read-only access to your own recipes, **may result in a temporary or permanent account block**.

## Install on Debian 12 amd64

Use a Debian 12 host or LXC with systemd, working DNS, a current clock and outbound HTTPS. Clone this repository and run the following from its root with Go 1.25+; Debian 12's stock Go is older.

```sh
go test ./...
mkdir -p dist
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/paprika-mcp .
scp dist/paprika-mcp paprika-mcp.service verify_backup.py user@YOUR-LXC:/tmp/
```

Alternatively, download the `paprika-mcp-linux-amd64` artifact from a successful [CI run](https://github.com/gabrielfreiberg/smoked-paprika/actions/workflows/ci.yml) on `main`. Extract it and run `scp dist/paprika-mcp paprika-mcp.service verify_backup.py user@YOUR-LXC:/tmp/` from the extracted directory. CI runs the tests against local fixtures and needs no Paprika credentials.

In the container:

```sh
sudo apt-get update
sudo apt-get install -y ca-certificates python3 tzdata
sudo install -m 0755 /tmp/paprika-mcp /usr/local/bin/paprika-mcp
sudo install -m 0644 /tmp/paprika-mcp.service /etc/systemd/system/
sudo install -m 0755 /tmp/verify_backup.py /usr/local/bin/paprika-verify
sudo touch /etc/paprika-mcp.env
sudo chmod 600 /etc/paprika-mcp.env
sudoedit /etc/paprika-mcp.env
```

Example `/etc/paprika-mcp.env` (replace the values; no `export` prefix):

```ini
PAPRIKA_TOKEN='your existing Paprika Cloud token'
MCP_BEARER_TOKEN='a separate random secret for MCP clients'
HOST=127.0.0.1
PORT=8080
SYNC_INTERVAL=5m
TIMEZONE=America/New_York
WEEK_START=monday
```

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now paprika-mcp
sudo journalctl -u paprika-mcp -f
```

Look for `sync complete`. After changing the environment or binary, use `sudo systemctl restart paprika-mcp`. The [unit](paprika-mcp.service) uses a systemd-managed user and private state directory. If an unprivileged LXC denies mount namespaces (`226/NAMESPACE`), check the LXC's systemd/nesting settings on Proxmox.

### Environment

| Variable | Meaning |
|---|---|
| `PAPRIKA_TOKEN` | Paprika Cloud token, **without** `Bearer `. Preferred and tested authentication method. |
| `PAPRIKA_EMAIL`, `PAPRIKA_PASSWORD` | Alternative form login, also used on HTTP 401 if both are set. This login flow was inferred from the Mac app; live testing used a token. |
| `MCP_BEARER_TOKEN` | **Required for non-loopback binds**, including LAN addresses, `0.0.0.0` and `::`. The server refuses to start without it on those addresses. When configured, clients must send `Authorization: Bearer …`. Generate a random secret for MCP; never reuse the Paprika token. |
| `HOST`, `PORT` | Defaults `127.0.0.1`, `8080`. Only a loopback address (e.g. `127.0.0.1` or `::1`) allows local use without a token. |
| `SYNC_INTERVAL` | Delay after a refresh, e.g. `90s`, `5m` (default), `1h`. |
| `TIMEZONE` | IANA location for today's date and timed calendar exports. Defaults to `UTC`. Install `tzdata` for local zones. |
| `WEEK_START` | `monday` (default) or `sunday`. |
| `CACHE_DIR` | Default `./cache`; systemd `/var/lib/paprika-mcp/cache`. Private recipe JSON and checksum-indexed photo cache. |
| `BACKUP_DIR` | Default `./backups`; systemd `/var/lib/paprika-mcp/backups`. Use a subdirectory of `/var/lib/paprika-mcp` with the supplied unit, or mount backup storage there with suitable write permissions. |

All credentials are read from the environment. The program takes no command-line arguments. For local development, set the variables in your shell and run `go run .`. Keep custom cache and backup directories outside the repository; both contain private data.

Set `MCP_BEARER_TOKEN` whenever a reverse proxy or tunnel exposes `/mcp` to other users, even if the server listens on loopback. Without a token, anyone who can reach the endpoint can read and edit your recipes, meal plans and menus.

## Connect with MCP Inspector

For a loopback-only service, forward the port from your workstation:

```sh
ssh -N -L 8080:127.0.0.1:8080 user@YOUR-LXC
```

In another terminal with a supported Node.js version (tested with 24.22.1):

```sh
npx @modelcontextprotocol/inspector@2.20.0
```

Open Inspector's local link, choose **Streamable HTTP**, set the URL to `http://127.0.0.1:8080/mcp`, and enter the MCP bearer token in the authentication UI if configured. Connect → **Tools** → **List Tools**. Increase the client request timeout for full backups (allow several minutes). A browser GET alone is not an MCP request: this server uses stateless POST with JSON responses. GET/DELETE may return 405.

CLI example for an unauthenticated loopback instance:

```sh
npx @modelcontextprotocol/inspector@2.20.0 --cli http://127.0.0.1:8080/mcp \
  --transport http --method tools/call --tool-name search_recipes --tool-arg ingredient=lemon
```

### Tool inputs

| Tool | JSON example |
|---|---|
| `list_categories` | `{"hierarchical":true,"counts":true,"cookbook":"Family"}` |
| `get_category` | `{"uid":"CATEGORY_UID"}` |
| `list_cookbooks` | `{}` |
| `search_recipes` | `{"query":"soup","ingredient":"onion","min_rating":4,"max_total_minutes":30,"sort":"rating"}` |
| `list_recipes` | `{"category":"Dinner","cookbook":"Family","offset":0,"limit":25}` |
| `get_recipe` | `{"id":"RECIPE_UID"}` |
| `list_trash` | `{"limit":10}` |
| `backup_recipes` | `{}` |
| `create_recipe` | `{"name":"MCP TEST","ingredients":"1 cup water","directions":"Stir."}` |
| `update_recipe` | `{"id":"NEW_TEST_UID","notes":"Test edit","rating":3}` |
| `set_recipe_photo` | `{"id":"NEW_TEST_UID","image_url":"https://images.example.com/recipe.jpg"}` |
| `delete_recipe` | `{"id":"NEW_TEST_UID"}` |
| `restore_recipe` | `{"id":"NEW_TEST_UID"}` |
| `create_category` | `{"name":"Soups","parent_uid":"PARENT_CATEGORY_UID"}` |
| `rename_category` | `{"uid":"CATEGORY_UID","name":"Soups and stews"}` |
| `move_category` | `{"uid":"CATEGORY_UID","parent_uid":""}` |
| `reorder_categories` | `{"parent_uid":"PARENT_UID","uids":["FIRST","SECOND"],"preview":true}` |
| `delete_category` | `{"uid":"CATEGORY_UID","preview":true}` |
| `categorize_recipe` | `{"id":"RECIPE_UID","add":["CATEGORY_UID"],"remove":["OTHER_UID"]}` |

### Finding recipes

`search_recipes` and `list_recipes` show active recipes; `list_trash` shows only recipes in Trash. All three accept `category` and `cookbook` (exact name or UID, case-insensitive), `offset` and `limit`. Pass `next_offset` back as `offset` with the same filters. Search defaults to 10 results (maximum 50); the lists default to 25 (maximum 100). Use summary `id` / full record `uid` as an opaque string. Full reads include photo metadata and exclude temporary signed download URLs.

`search_recipes` combines filters with AND:

- `query` matches a case-insensitive substring in **any** of name, ingredients, directions, notes, description or source. To target individual fields, use `name`, `ingredient`, `directions`, `notes`, `description` or `source`.
- `categories` accepts names or UIDs. Set `category_match` to `any` (default) or `all`. `exclude_categories` rejects any matching recipe; `uncategorized:true` requires no active categories. `include_subcategories:true` extends category matches to descendants and also works with `category` on both lists.
- `min_rating` accepts 0–5. `favorites_only` and `pinned_only` are boolean switches.
- `max_total_minutes`, `max_cook_minutes` and `max_prep_minutes` are inclusive, nonnegative limits. For **under** 30 minutes, use `29`. Numeric minutes take precedence, including zero. When absent, the server parses the corresponding time text, e.g. `25 mins`, `1 hr 15 min`, `1½ hours`, `1:30` or `10–15 min` (uses the longer end). Unknown times are excluded only when that time is filtered.
- `sort` accepts `name` (alphabetical, default), `rating` (highest first) or `recent` (newest creation date first). Ties use name, then UID.

Cookbooks are read-only. `list_cookbooks` returns each book's name, UID and `is_default` flag. Recipes without an explicit membership or cookbook use the default book.

### Changing recipes and categories

Create requires `name`; update requires `id` and at least one edit. Other editable fields are `description`, `ingredients`, `directions`, `notes`, `nutritional_info`, `servings`, `difficulty`, `prep_time`, `cook_time`, `total_time`, `source`, `source_url`, `rating` (0–5), `on_favorites`, `is_pinned`, and `categories` (array of category UIDs). Omit fields to keep them; use `""`, `false`, `0`, or `[]` to clear applicable fields. Categories replace the list.

`delete_recipe` moves one recipe to Trash. Find its ID with `list_trash` and pass it to `restore_recipe`. Restore refuses active and permanently deleted records. There is no purge operation.

`create_category` takes a name and optional `parent_uid` and `cookbook_uid`. A child inherits the parent's cookbook. `move_category` accepts a new parent or `""` for the root; cross-cookbook moves and cycles are rejected. `rename_category` changes the name wherever the category is used. `reorder_categories` expects every sibling UID once. Omit the parent for roots; specify `cookbook_uid` for a nondefault cookbook. Choose **Custom** order in Paprika to see the result.

`delete_category` reports directly affected recipe UIDs (including Trash) and children that will move to the root. Use `preview:true` to inspect the impact. For a populated category, omit `preview` and set `confirm:true` to proceed. This deletes the category, not its recipes. Built-in views such as Favorites are not category records. Counts in `list_categories` and `get_category` cover directly assigned active recipes.

`set_recipe_photo` adds or replaces the main image of an active recipe. Supply **exactly one** of `image_url` (direct public HTTPS on port 443, no redirects or embedded credentials) or `image_base64` (standard base64 without a data URL prefix). JPEG and PNG inputs are limited to 5 MiB and 16 megapixels. JPEG bytes are preserved; PNGs are converted to JPEG with a white background. The uploaded JPEG must also fit in 5 MiB. The tool returns its SHA-256 as `photo_hash`. Gallery records are left intact.

### Meal planning

Dates are `YYYY-MM-DD` calendar days. Ranges include both endpoints. Meal types can be given by UID or exact case-insensitive name; use the UID for duplicate names. A scheduled entry is a linked recipe, a note or a standalone ingredient. Supply exactly one of `recipe_uid`, `note` or `ingredient` when adding an entry. Recipe entries accept `scale` as a numeric multiplier, a fraction (`"3/2"`) or a percentage (`"50%"`); `1` resets it. Edits preserve the kind and recipe identity.

| Tool | JSON example |
|---|---|
| `get_meal_plan` | `{"view":"week","date":"2027-01-04"}` |
| `get_meal` | `{"uid":"MEAL_UID"}` |
| `search_meals` | `{"query":"soup","meal_type":"Dinner","kind":"recipe","sort":"desc","limit":10}` |
| `get_meal_history` | `{"start_date":"2027-01-01","end_date":"2027-01-31","sort":"least","include_unscheduled":true}` |
| `create_meal` | `{"date":"2027-01-04","meal_type":"Dinner","recipe_uid":"RECIPE_UID","scale":2}` |
| `update_meal` | `{"uid":"NOTE_UID","text":"Leftovers","meal_type":"Lunch"}` |
| `move_meal` | `{"uid":"MEAL_UID","date":"2027-01-05"}` |
| `copy_meal` | `{"uid":"MEAL_UID","date":"2027-01-06","meal_type":"Lunch"}` |
| `delete_meal` | `{"uid":"MEAL_UID"}` |
| `reorder_meals` | `{"date":"2027-01-04","meal_type":"Dinner","uids":["FIRST","SECOND"]}` |
| `create_meal_plan` | `{"meals":[{"date":"2027-01-04","meal_type":"Lunch","note":"Leftovers"},{"date":"2027-01-05","meal_type":"Breakfast","ingredient":"Fruit"}],"preview":true}` |
| `copy_meal_plan` | `{"start_date":"2027-01-04","end_date":"2027-01-10","target_start_date":"2027-01-11","preview":true}` |
| `clear_meal_plan` | `{"start_date":"2027-01-04","end_date":"2027-01-10","meal_type":"Dinner","preview":true}` |
| `export_meal_plan` | `{"view":"month","date":"2027-01-01","format":"ical"}` |

`get_meal_plan` and `export_meal_plan` accept `day` (default), `week` or `month`, anchored on `date` (default today), or an explicit `start_date` and `end_date`. Optionally select a `meal_type`. Export returns `content` as `markdown` or `ical` text for a one-time calendar import. Timed events use the configured zone; all-day events keep their dates.

`search_meals` combines optional `start_date`, `end_date`, `meal_type`, `recipe_uid`, `recipe_name`, `category`, `cookbook`, `kind` and `query` filters. Results sort by date (`asc` or `desc`), type, then display order. `get_meal_history` summarizes **scheduled** recipes through `end_date` (default today), sorted by `frequency`, `recent` or `least`. Set `include_unscheduled:true` to include active recipes with zero matches. Meal search, history and menu listings use `offset`, `limit` (default 25, max 100) and `next_offset`.

Moves keep UIDs; copies get new ones. Bulk creation, copying and menu application append entries and report already occupied slots in `conflicts`. Use `preview:true` to validate without saving. A preview's new UIDs are provisional. `clear_meal_plan` defaults to preview: review `meals`, then repeat the same range and filters with the returned `confirmation` token and **omit** `preview`. A changed selection invalidates the token. Removing meals never deletes linked recipes. Collection writes are limited to 500 records per collection per call.

### Meal types

| Tool | JSON example |
|---|---|
| `list_meal_types` | `{}` |
| `create_meal_type` | `{"name":"Brunch","color":"#347A42","export_time":"10:30"}` |
| `update_meal_type` | `{"uid":"TYPE_UID","export_all_day":true}` |
| `delete_meal_type` | `{"uid":"CUSTOM_TYPE_UID"}` |
| `reorder_meal_types` | `{"uids":["FIRST","SECOND","THIRD","FOURTH"],"preview":true}` |

Use `HH:MM` for `export_time` on writes. The list returns Paprika's raw seconds since local midnight. New types default to all-day unless a time is supplied. Built-in types and types used by meals or menu items cannot be deleted. All reorder tools require each UID in the selected group exactly once and accept `preview:true`.

### Reusable menus

| Tool | JSON example |
|---|---|
| `list_menus` | `{"query":"week"}` |
| `get_menu` | `{"uid":"MENU_UID"}` |
| `create_menu` | `{"name":"Weeknight dinners","days":5}` |
| `update_menu` | `{"uid":"MENU_UID","notes":"Prepare ahead","days":7}` |
| `duplicate_menu` | `{"uid":"MENU_UID","name":"Alternate week","preview":true}` |
| `save_meal_plan_as_menu` | `{"start_date":"2027-01-04","end_date":"2027-01-10","name":"My week","preview":true}` |
| `add_menu_item` | `{"menu_uid":"MENU_UID","day":1,"meal_type":"Dinner","recipe_uid":"RECIPE_UID","scale":"1/2"}` |
| `update_menu_item` | `{"uid":"ITEM_UID","day":2,"scale":1}` |
| `delete_menu_item` | `{"uid":"ITEM_UID"}` |
| `reorder_menu_items` | `{"menu_uid":"MENU_UID","day":2,"uids":["FIRST","SECOND"]}` |
| `reorder_menus` | `{"uids":["FIRST","SECOND"]}` |
| `apply_menu` | `{"uid":"MENU_UID","start_date":"2027-01-11","meal_type":"Dinner","preview":true}` |
| `delete_menu` | `{"uid":"MENU_UID","preview":true}` |

Menus have 1–366 days, numbered from 1. They preserve empty days and recipe scales. A menu item can omit its meal type; supply a fallback `meal_type` when applying it. Day 1 maps to `start_date`. To shrink a menu, move or remove items outside the new length first. Deleting a populated menu requires `confirm:true` and removes only that template and its items.

Menu and item changes use separate Cloud requests. The server checks both collections again after notifying other devices. If a write fails partway or returns `notified:false`, use **Sync Now** and check the menu and its items in Paprika before retrying.

**For a live smoke test:** finish and verify `backup_recipes` first. Create dedicated `MCP TEST` records, save their returned UIDs, and use only those UIDs for edits and cleanup. Never select a write target by a name match. If a write times out, check the app before retrying.

## Claude on web and phone

Claude connects from Anthropic's servers. A local URL, SSH forward or phone VPN alone won't work. Set `MCP_BEARER_TOKEN`, then make **only the authenticated endpoint** reachable at a public HTTPS URL on port 443. For example, with Caddy on the same container, DNS and inbound HTTPS configured:

```caddyfile
recipes.example.com {
    reverse_proxy /mcp 127.0.0.1:8080 {
        header_up Host 127.0.0.1:8080
    }
}
```

The upstream Host setting allows the SDK's loopback DNS-rebinding protection to remain enabled. Keep the `Authorization` header intact. This is ordinary TLS termination; MCP runs natively in the service.

On Claude web, open **Settings → Connectors → Add custom connector**, enter `https://recipes.example.com/mcp`, choose **API key → Authorization: Bearer**, and paste only the **MCP** secret. Enable the connector in a conversation on your phone using the same Claude account. See [Claude's network and sign-in instructions](https://support.claude.com/en/articles/11175166-get-started-with-custom-connectors-using-remote-mcp).

## Sync and backups

At startup, the service loads the cloud manifest and verifies cached IDs and hashes. It fetches missing or changed records, checks revisions again, then atomically publishes a sorted in-memory index. Tools report loading until the first complete sync. A cold start can take several minutes for large libraries; restarts reuse verified records. Later refresh failures keep the last complete snapshot and log an error. Clear the cache when switching accounts; it can contain previously downloaded recipes and images. The service never uses an offline cache as a substitute for initial cloud verification.

Writes fetch the latest record before a partial update, preserve unrelated fields, read back the saved revision, and POST a sync notification. Delete moves one recipe to Trash. Offline clients may need **Sync Now**. Concurrent edits from other devices can still race a read/replace. See [API_NOTES.md](API_NOTES.md) for the unofficial protocol and evidence.

Call `backup_recipes` with `{}` to refresh the manifest and create a private UTC-timestamped directory. For a long download the tool returns `status: running` after 30 seconds. Use `{"status_only":true}` to check the last job since service start. **Wait for `status: complete` and a directory** before relying on the backup. Only one job runs at once.

`library.json` format 2 holds all recipes (including Trash), categories, cookbooks and memberships, photo metadata, image references, `meals`, `mealtypes`, `menus` and `menuitems`. The verifier also accepts older format 1 archives without the planner. `images/*.json` contain MIME type and base64 `data`; identical images are stored once. `assets` maps a `kind` (`recipe` main image or `photo` gallery image) and `uid` to its file and SHA-256. A failed download, checksum mismatch or revision change fails the backup rather than publishing a partial snapshot. Backups are retained until you remove them.

Verify the returned directory and optionally recover the original image files into a **new** directory:

```sh
sudo paprika-verify /var/lib/paprika-mcp/backups/paprika-TIMESTAMP
sudo paprika-verify /var/lib/paprika-mcp/backups/paprika-TIMESTAMP --extract /root/recovered-images
```

Copy the entire snapshot off the container for safekeeping. This is a JSON recovery archive, not a `.paprikarecipes` import. To recover a recipe, use `restore_recipe` if it is still in Trash. Otherwise, use the archived editable fields with `create_recipe`, remap category UIDs if needed, set the main image with `set_recipe_photo` and attach gallery images in the app. No restore operation runs automatically.

### If a cloud photo is empty or unavailable

Paprika Cloud can return an empty image even when a synced device has an intact copy. If a backup fails for this reason, seed the server's cache from that device. Backups reuse local images only when their SHA-256 matches Paprika's current metadata. The exported backup always includes its own image data.

On the Mac, with Paprika fully synced:

```sh
python3 seed_photos.py paprika-images.tar
scp paprika-images.tar user@YOUR-LXC:~/
```

On the container, after starting the service, using the default cache directory and the archive you just generated:

```sh
cache=/var/lib/paprika-mcp/cache
sudo mkdir -p "$cache/images"
sudo chmod 700 "$cache/images"
sudo tar --no-same-owner -xf "$HOME/paprika-images.tar" -C "$cache/images"
sudo chown -R --reference="$cache" "$cache/images"
```

Run `backup_recipes` again. The optional helper reads the Mac database in read-only mode and exports only photos matching the library's hashes. Keep the private tar somewhere safe or remove both temporary copies after verifying the backup. If another device holds a missing original, the raw file can also be placed in `CACHE_DIR/images` under its lowercase SHA-256 hex filename, readable by the service user.

## License

[MIT](LICENSE)
