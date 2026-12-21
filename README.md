# Smoked Paprika

A single-account MCP server for Paprika Recipe Manager 4. It speaks **Streamable HTTP** at `/mcp`, directly from a Go binary. All eight operations are tools. The Linux build needs neither a running Mac nor Paprika installed on the server.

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
sudo apt-get install -y ca-certificates python3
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
| `CACHE_DIR` | Default `./cache`; systemd `/var/lib/paprika-mcp/cache`. Private recipe JSON and checksum-indexed photo cache. |
| `BACKUP_DIR` | Default `./backups`; systemd `/var/lib/paprika-mcp/backups`. Use a subdirectory of `/var/lib/paprika-mcp` with the supplied unit, or mount backup storage there with suitable write permissions. |

All credentials are read from the environment. The program takes no command-line arguments. For local development, set the variables in your shell and run `go run .`. Keep custom cache and backup directories outside the repository; both contain private data.

Set `MCP_BEARER_TOKEN` whenever a reverse proxy or tunnel exposes `/mcp` to other users, even if the server listens on loopback. Without a token, anyone who can reach the endpoint can read and edit your recipes.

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
| `list_categories` | `{}` |
| `search_recipes` | `{"name":"soup","ingredient":"onion","category":"Dinner","limit":10}` |
| `list_recipes` | `{"category":"Dinner","offset":0,"limit":25}` |
| `get_recipe` | `{"id":"RECIPE_UID"}` |
| `backup_recipes` | `{}` |
| `create_recipe` | `{"name":"MCP TEST","ingredients":"1 cup water","directions":"Stir."}` |
| `update_recipe` | `{"id":"NEW_TEST_UID","notes":"Test edit","rating":3}` |
| `delete_recipe` | `{"id":"NEW_TEST_UID"}` |

Search is case-insensitive. `query` searches the name **or** ingredients; explicit filters combine with AND. Categories match by exact name or UID. Search returns up to 50 summaries (default 10); list returns up to 100 (default 25). Pass `next_offset` back as `offset`. Search and list hide Trash. Use summary `id` / full record `uid` as an opaque string. Full reads include photo metadata and exclude temporary signed download URLs.

Create requires `name`; update requires `id` and at least one edit. Other editable fields are `description`, `ingredients`, `directions`, `notes`, `nutritional_info`, `servings`, `difficulty`, `prep_time`, `cook_time`, `total_time`, `source`, `source_url`, `rating` (0–5), `on_favorites`, `is_pinned`, and `categories` (array of category UIDs). Omit fields to keep them; use `""`, `false`, `0`, or `[]` to clear applicable fields. Categories replace the list.

**For a live smoke test:** finish and verify `backup_recipes` first. Create `MCP TEST` once, save the returned ID, use only that ID for get/update/delete, and verify `in_trash: true`. Never select a write target by a name match. If a write times out, check the app before retrying.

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

`library.json` holds all recipes (including Trash), categories, cookbooks, photo metadata and image references. `images/*.json` contain MIME type and base64 `data`; identical images are stored once. `assets` maps a `kind` (`recipe` main image or `photo` gallery image) and `uid` to its file and SHA-256. A failed download, checksum mismatch or revision change fails the backup rather than publishing a partial snapshot. Backups are retained until you remove them.

Verify the returned directory and optionally recover the original image files into a **new** directory:

```sh
sudo paprika-verify /var/lib/paprika-mcp/backups/paprika-TIMESTAMP
sudo paprika-verify /var/lib/paprika-mcp/backups/paprika-TIMESTAMP --extract /root/recovered-images
```

Copy the entire snapshot off the container for safekeeping. This is a JSON recovery archive, not a `.paprikarecipes` import. To recover a recipe, restore it directly from Paprika Trash if available; otherwise use the archived editable fields with `create_recipe`, remap category UIDs if needed, then attach the decoded images in the app. No restore operation runs automatically.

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
