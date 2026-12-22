# Folder Sync online

The hosted Agent Sync tab controls the Windows Agent running on the user's own PC. The Agent stays local and watches local folders; the HTTPS site is its dashboard. The **Classic scan** tab remains available for browser-based manual sync.

## First-time setup

1. Deploy the complete contents of this folder to GitHub Pages at `https://glaciercold101.github.io/agentfoldersync/`. Keep `downloads/foldersync-agent.exe` in the published output.
2. Open the site in a supported desktop browser while online.
3. Choose **Download Windows Agent**, save the EXE somewhere permanent, and run it manually. Browsers cannot execute downloads automatically. Windows SmartScreen or antivirus may warn because this build is unsigned; approve only if you trust the source.
4. The Agent opens its local window. In the Agent panel, choose **Show website pairing code**.
5. Return to the hosted site's Agent Sync tab, enter the code, and select **Connect local Agent**. Approve the browser's local-network access prompt if shown.
6. Add folder pairs and manage the live sync from the hosted dashboard. The Agent keeps watching while the Windows process is running, even if the hosted page closes.

The Classic tab uses the File System Access API and syncs only while that tab is open. It does not require the Windows Agent. Folder contents are not uploaded by either workflow.

## Local Agent security

- The EXE binds only to `127.0.0.1`; it is not exposed as a server on the network.
- Hosted API requests are accepted only from the exact HTTPS origin `https://glaciercold101.github.io`, and require a random 256-bit pairing token shown only in the local Agent UI. The token is stored by the Agent under `%APPDATA%\FolderSyncAgent` and is kept only in memory in the hosted page; paste it only into this site's HTTPS page.
- GitHub Pages project sites under the same account share the origin `https://glaciercold101.github.io`; CORS cannot distinguish the `/agentfoldersync/` path. The pairing token is therefore required for every hosted Agent API operation. Protect the GitHub account and avoid pasting the pairing code into another site.
- The remote event stream uses short-lived stream tickets rather than placing the pairing token in the URL.
- The local Agent API rejects other origins and non-loopback hosts. This package does not enable wildcard CORS.
- To revoke a pairing code, exit the Agent, delete `%APPDATA%\FolderSyncAgent\web-pairing-token`, and restart it; the Agent creates a new code.

## Browser and hosting constraints

- Use HTTPS for deployed pages. The service worker caches the app shell after the first successful online visit; that first visit cannot be offline.
- The hosted dashboard's local-network connection is supported in current desktop Chrome/Edge. Browser versions may ask permission to access the local Agent. Firefox, Safari, and mobile browsers may not support the Classic folder picker or localhost connection flow.
- The downloaded Agent is Windows-only, unsigned, and built from the included `agent-source/` Go source. It is not an installer.
- If a custom domain is configured for Pages, rebuild or run the Agent with `--web-origin https://your-domain.example` (origin only, no path). Do not use `*`.
- The website itself does not run a watcher. Agent Sync requires the downloaded Windows process; Classic sync requires an open browser page.

## Included Agent artifact

`downloads/foldersync-agent.exe` is the Windows Agent v0.3.0. SHA-256:

`53652892EAB1D30BE9EFB6D8EEE38B45B6ECBC048F80C50EAF0472C2E4BB0254`
