# PC Remote Companion

A small Windows service that runs next to Apollo and gives the PC Remote iPhone app:

- **Status:** CPU, memory, GPU (via `nvidia-smi`), uptime, who is signed in (or that Windows is at the sign-in screen), whether Apollo is running, and whether Tailscale reaches your phone directly or through a relay.
- **Restart and shutdown** (with cancel). Sleep is refused on purpose, since nothing at home could wake the PC.
- **File transfer** in the folders you allow (Desktop, Documents, Downloads by default): browse, resumable download (HTTP Range) and resumable upload.

## Security

- Listens **only on the PC's Tailscale IPv4 address** (never `0.0.0.0`), waits for Tailscale at boot, and rebinds if the address changes.
- Rejects any client outside `100.64.0.0/10` and `fd7a:115c:a1e0::/48`.
- Every request needs `Authorization: Bearer <token>`. The token is created on first run.
- `install` adds a Windows Firewall rule for its port that only allows `100.64.0.0/10`.
- Uploads never replace an existing file unless `allow_overwrite` is set in the config.

## One-click setup: PCRemoteSetup.exe

Download `PCRemoteSetup.exe` from the latest "PC Remote Setup" release and double-click it. It asks for administrator rights once, then:

1. Installs Apollo (latest release, silently) if it's missing, makes a login for Apollo's settings page if there isn't one, and makes sure its service runs at boot.
2. Installs Tailscale (latest MSI, checksum checked) if it's missing, opens the Tailscale sign-in in the browser, and turns on unattended mode so the PC stays reachable at the Windows sign-in screen.
3. Installs this companion service and its Tailscale-only firewall rule.
4. If Windscribe is installed, shows the exact split-tunnel entries for this PC (Tailscale's service and the detected home subnet) and opens Windscribe. Windscribe can't be set from outside the app.
5. Offers to turn off sleep and hibernation on mains power.
6. Pairs the iPhone: type the PIN the app shows and it's sent to Apollo for you.
7. Shows the address, the companion code and Apollo's login, and can save them to a file on the Desktop.

Every step checks what's already done, so running it again is safe and repairs a broken setup. `PCRemoteSetup.exe setup --ci` runs only the install steps, without prompts; CI uses it to test the installs on a clean Windows machine.

The companion code looks like `K7QM-2XDP-HN4R-WZ8A-T3FB`. Dashes, spaces and case don't matter when typing it. Older 48-character codes keep working.

## Install by hand (Administrator terminal)

```
pcremote-companion.exe install
```

The setup exe and the companion are the same program. It copies itself to `C:\Program Files\PCRemoteCompanion`, starts at boot as a service (before anyone signs in), and prints the port (47900) and the token to enter in the app. Other commands: `token`, `new-token`, `uninstall`, `run` (foreground, for testing).

Config: `C:\ProgramData\PCRemoteCompanion\config.json`. Log: `companion.log` in the same folder.

## API

All under `http://<tailscale-ip>:47900/api/v1/`, with the bearer token.

| Method | Path | What |
| --- | --- | --- |
| GET | `ping` | Version check |
| GET | `status` | PC status JSON |
| POST | `power` | `{"action":"restart"\|"shutdown"\|"cancel","delay_s":5}` |
| GET | `roots` | Allowed folders |
| GET | `files?root=Desktop&path=sub` | List a folder |
| GET | `files/download?root&path` | Download, supports `Range` |
| GET | `files/upload?root&path` | `{"received":N}` bytes stored so far |
| PUT | `files/upload?root&path&offset=N` | Write the next chunk at N |
| POST | `files/upload?root&path&finish=1` | Move the finished file into place |
| POST | `files/mkdir?root&path` | Make a folder |
