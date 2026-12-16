# Homebase on a Linux host

For a small always-on machine (a mini PC, say) that hosts the apps. Tested in
an Ubuntu 26.04 container running systemd, not yet on a real machine; any
distribution with systemd should do. The
Windows PC can keep its own homebase for what needs its GPU (Ollama, Away):
the two don't know about each other, and each has its own config.

|                      | Windows                         | Linux                                  |
| -------------------- | ------------------------------- | -------------------------------------- |
| Config in this repo  | `deploy/homebase.json`          | `deploy/homebase.linux.json`           |
| Starts at boot with  | a scheduled task                | a systemd user service                 |
| Install              | `scripts/install-windows.ps1`   | `scripts/install-linux.sh`             |
| Update from the Mac  | `make update APP=x`             | `make update APP=x HOST=mini`          |
| No orphaned apps     | Job Object                      | the service's control group            |
| CPU/memory readings  | Windows API                     | `/proc`                                |

## Setting up the machine

1. Install Ubuntu 26.04 LTS:
   - **Desktop**, if it'll have a screen: you get the [Homebase app](#the-homebase-app).
     Let the Mac in with `sudo apt install openssh-server`, and stop the machine
     going to sleep, which would take your apps down with it:
     `sudo systemctl mask sleep.target suspend.target hibernate.target`
   - **Server**, if it won't. Tick "Install OpenSSH server".
2. In its BIOS, set it to power on by itself after a power cut.
3. Install [Tailscale](https://tailscale.com/download/linux), then `sudo tailscale up`.
4. Install the tools, and [Go](https://go.dev/doc/install) from go.dev (the
   one in Ubuntu's own packages is older than `go.mod` asks for):

   ```bash
   sudo apt install git curl python3 procps
   ```

5. On the Mac, give it a short name in `~/.ssh/config` (here `mini`), and copy
   your key over with `ssh-copy-id mini`:

   ```
   Host mini
       HostName <its Tailscale name>
       User <your account there>
   ```

6. Let git on the mini read your private repos, e.g. with `gh auth login`.

## Installing homebase

On the mini, as yourself (the script asks for sudo when it needs it):

```bash
git clone https://github.com/MasonKimball05/homebase.git ~/projects/homebase
~/projects/homebase/scripts/install-linux.sh
```

Then the firewall, if the script says it's off. **The dashboard has no login**,
so without this anyone on your home network can open it:

```bash
sudo ufw allow 22/tcp
sudo ufw allow in on tailscale0
sudo ufw enable
```

The second rule covers the apps' ports too, so a new app needs no new rule.

The service runs as you, not root, and needs no sudo afterwards:

```bash
systemctl --user status homebase     # or stop, start, restart
journalctl --user -u homebase -f     # homebase's own log (the apps' are on the dashboard)
```

## The Homebase app

On a machine with a desktop, the install script also adds **Homebase** to the
app menu: the dashboard in its own window, with your apps' links opening in
the browser. It's a window onto the service, not the service itself, so
closing it stops nothing. Its menu can restart or stop Homebase (and every app
with it), and if Homebase isn't running, it offers to start it.

It's one Python file, `desktop/linux/homebase-app`, using the GTK libraries
Ubuntu's desktop comes with, so there's nothing to build. `make update
APP=homebase HOST=mini` updates it too. If you add a desktop later, run
`scripts/install-linux-app.sh`.

## Adding an app

Add it to `deploy/homebase.linux.json`, push, and run
`make update APP=homebase HOST=mini`. If only the app list changed, the other
apps keep running through it. As on Windows, the file in the repo is
the one that counts: the update copies it over the one on the machine.

```jsonc
{
  "name": "sentinel",
  "title": "go-sentinel",
  "dir": "${HOME}/apps/sentinel",
  "command": "sentinel",
  "args": ["-serve", "-no-open", "-addr", "0.0.0.0:8484", "-watch", "5m",
           "-config", "${HOME}/projects/go-sentinel/sentinel.json"],
  "env_file": "${HOME}/apps/sentinel/sentinel.env",
  "url": "http://mini:8484/",
  "health": "http://127.0.0.1:8484/api/status",
  "autostart": true,
  "backup": ["sentinel-state.json"],
  "source": {
    "repo_dir": "${HOME}/projects/go-sentinel",
    "build": ["go", "build", "-o", "${HOME}/apps/sentinel/sentinel", "."]
  }
}
```

`${HOME}` (or any `${VAR}`) works in `dir`, `command`, `args`, `env_file` and
`source`. Build the app once by hand first: the update refuses a config whose
programs or folders don't exist yet.

`backup` is what to save each night, relative to `dir` ([README](../README.md#backups)).
Leave it out for an app with nothing worth keeping.

A new app's programs must be on the service's `PATH`, which is spelled out in
`deploy/homebase.service` (a service doesn't read your `.profile`).

### What each app from the Windows PC will need

None of these have been tried on Linux yet. Copy each one's data folder and
`.env` file over as well, with the old copy stopped.

- **sentinel, daybook-web, tally-web, shelf** (Go): only the paths change.
  tally-web listens on the machine's own Tailscale address, so that changes
  too. Shelf needs the media drives, so it may want to stay on the PC.
- **jobtracker** (.NET): needs the .NET SDK. The program is `JobTracker`, without `.exe`.
- **krakenlite, holotable** (Python): `python3`, and a new `.venv` for Holotable.
- **holobot** (Rust): needs Rust; paths change.
- **gradtrack** (Rails): needs Ruby, and a shell version of its
  `bin/update.ps1`.
- **comlink**: runs through WSL on Windows, so here its `run.sh` can run directly.

## What's different from Windows

- The processor's temperature shows here; Windows only tells administrators.
- Away's "when idle" mode needs the idle reporter, which is Windows-only. The
  On and Off modes don't.
- Stopping an app asks first (SIGTERM) and forces it only after
  `stop_timeout_sec` (default 10). Keep that under the service's
  `TimeoutStopSec` (60).
- If a homebase update doesn't come up, `update.sh` puts the previous version
  back by itself.
