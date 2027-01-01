# Setup

Installs newsagent on an Ubuntu/Debian host with systemd. All commands are one-liners.

1. [Credentials](#1-credentials)
2. [Install the Claude Code CLI](#2-install-the-claude-code-cli-on-the-host)
3. [Get newsagent](#3-get-newsagent)
4. [Install](#4-install-on-the-host)
5. [First run and enable](#5-first-run-and-enable)

Later: [After setup](#after-setup) · [Upgrade](#upgrade) · [Moving from npm](#moving-from-npm)

## 1. Credentials

| Secret | Where to get it |
|---|---|
| `CLAUDE_CODE_OAUTH_TOKEN` | run `claude setup-token` on a machine with a browser (needs a Pro/Max plan). The token is valid for one year. |
| `TELEGRAM_BOT_TOKEN` | Telegram: talk to @BotFather → `/newbot` |
| `X_CONSUMER_KEY`, `X_CONSUMER_SECRET`, `X_ACCESS_TOKEN`, `X_ACCESS_TOKEN_SECRET` | developer.x.com → your app → "Keys and tokens". The app needs Read permission. Generate the access token for your own account. Buy API credits (pay-per-use). |
| `SOCIALDATA_API_KEY` | only for `xsearch`: sign up at [socialdata.tools](https://socialdata.tools), create the key on the dashboard and top up there. |

Get the X and SocialData secrets only if you want to read X; each way needs its own. Telegram chat id: send any message to your new bot, then run:

```sh
curl -s "https://api.telegram.org/bot<TOKEN>/getUpdates" | grep -o '"chat":{"id":[0-9-]*'
```

## 2. Install the Claude Code CLI (on the host)

From Anthropic's signed apt repository (stable channel). No Node.js or npm is needed. Moving a host from the earlier npm install? Do [Moving from npm](#moving-from-npm) instead.

Download the signing key to a temporary file and check it:

```sh
curl -fsSL https://downloads.claude.ai/keys/claude-code.asc -o /tmp/claude-code.asc && gpg --show-keys /tmp/claude-code.asc
```

The only fingerprint printed must be `31DDDE24DDFAB679F42D7BD2BAA929FF1A7ECACE`; if not, stop. Then install the key, add the repository and install:

```sh
sudo install -D -m 0644 /tmp/claude-code.asc /etc/apt/keyrings/claude-code.asc && echo "deb [signed-by=/etc/apt/keyrings/claude-code.asc] https://downloads.claude.ai/claude-code/apt/stable stable main" | sudo tee /etc/apt/sources.list.d/claude-code.list && sudo apt update && sudo apt install claude-code
```

Check the binary the services will find. They run as a dynamic user with the default `PATH`, so a `claude` in your home directory doesn't count. The last line must name the `claude-code` package:

```sh
p=$(env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin sh -c 'command -v claude') && echo "$p" && "$p" --version && dpkg -S "$(readlink -f "$p")"
```

Step 5's first run then tests it inside the services' sandbox.

It never updates itself. To update it (and nothing else):

```sh
sudo apt update && sudo apt install --only-upgrade claude-code
```

## 3. Get newsagent

You need the binary, plus the systemd units, scripts and example files in [`deploy/`](../deploy). This step puts all of them into `/tmp/` on the host.

### From source

Needs Go 1.27.4 or newer (see [`go.mod`](../go.mod)). The binary and `deploy/` always match. Get the code, on the host or on another machine:

```sh
git clone https://github.com/al-maisan/newsagent && cd newsagent
```

If you are on the host, build and copy (`make build` makes a static binary):

```sh
make build && cp newsagent deploy/* /tmp/
```

If you are on another machine, put your host's name in place of `myhost`:

```sh
make build && scp newsagent deploy/* myhost:/tmp/
```

### Release binary

For Linux amd64, static, with signed checksums; no Go needed.

Use a release with the docs of its tag: this page describes `main`, which can be newer. v0.9.1 and older don't work with this page.

Download the three files of the [release](https://github.com/al-maisan/newsagent/releases/latest) (`newsagent-<version>-linux-amd64`, `SHA256SUMS`, `SHA256SUMS.asc`) into a checkout of this repository. Import the maintainer's public key once:

```sh
curl -fsSL https://github.com/al-maisan.gpg | gpg --import
```

Check the signature and the checksum:

```sh
gpg --verify SHA256SUMS.asc SHA256SUMS && sha256sum -c SHA256SUMS
```

- `gpg` must print `Good signature`, and its `using RSA key` line must show `753B6ECF2B458FF3D19D568C1E0A288397AE739E`. It also warns `This key is not certified with a trusted signature!`. That is expected with a freshly imported key: the fingerprint is what you check.
- `sha256sum` must print `OK`.

Then switch the checkout to the same version, so `deploy/` matches the binary, and give the file its name (put your version in place of `v0.10.0`):

```sh
VERSION=v0.10.0; git checkout "$VERSION" && install -m 0755 "newsagent-$VERSION-linux-amd64" newsagent
```

Or build the release with `go install` instead of downloading it. Without `CGO_ENABLED=0` the binary is dynamically linked and may not run on a host with an older C library:

```sh
VERSION=v0.10.0; git checkout "$VERSION" && GOBIN="$PWD" CGO_ENABLED=0 go install "github.com/al-maisan/newsagent/cmd/newsagent@$VERSION"
```

Copy the files to `/tmp/` on the host as above, without `make build`.

## 4. Install (on the host)

Install the binary, the helper scripts and the systemd units:

```sh
sudo install -m 0755 /tmp/newsagent /usr/local/bin/ && sudo install -m 0755 /tmp/newsagent-apply-config /tmp/newsagent-notify-failure /usr/local/sbin/ && sudo install -m 0644 /tmp/newsagent-*.service /tmp/newsagent-*.timer /etc/systemd/system/ && sudo systemctl daemon-reload
```

**Stop here if you are [upgrading](#upgrade):** the next commands would overwrite your live secrets and config.

Create the secrets file and fill it in (which ones you need: [Secrets](configuration.md#secrets)). It stays root-only; systemd reads it before dropping privileges:

```sh
sudo install -d -m 0755 /etc/newsagent && sudo install -m 0600 /tmp/secrets.env.example /etc/newsagent/secrets.env && sudoedit /etc/newsagent/secrets.env
```

Make a copy of the example config and edit it:

```sh
cp /tmp/config.example.json /tmp/newsagent-config.json && ${EDITOR:-nano} /tmp/newsagent-config.json
```

- Set `telegram.chat_id` to your chat id, in quotes.
- Change `llm.interests` to what you care about.
- X is on in the example. Without X API keys, set `x.enabled` to `false`. With them, replace or remove the `REPLACE_OR_REMOVE` entry in `x.accounts`.

Check and install it. This prints `config OK` and `installed /etc/newsagent/config.json`, or the errors ([more](configuration.md#changing-the-config)):

```sh
sudo /usr/local/sbin/newsagent-apply-config /tmp/newsagent-config.json
```

## 5. First run and enable

Run one poll and look at its log. It must show `fetched` lines and no `claude cli` errors:

```sh
sudo systemctl start newsagent-poll.service; sudo journalctl -u newsagent-poll -n 50 --no-pager
```

Turn on polls, the two daily digests and the watchdog, which alarms when polls or digests stop:

```sh
sudo systemctl enable --now newsagent-poll.timer newsagent-digest.timer newsagent-watchdog.timer
```

Recommended: a daily [backup](operations.md#backup-and-restore) of the database:

```sh
sudo systemctl enable --now newsagent-backup.timer
```

Optional: hourly updates, 09:00–23:00:

```sh
sudo systemctl enable --now newsagent-hourly.timer
```

Each item still appears in one message only, so the 08:00 digest then holds the overnight news and the 18:00 digest only what came in after the 17:00 update (often little or nothing). Set `digest.each_item_once` to `false` to make the daily digests recap the hourly updates. Turn hourly updates off again with `sudo systemctl disable --now newsagent-hourly.timer`.

## After setup

- <a name="feedback-optional"></a>Vote on what newsagent sends: [Feedback](feedback.md)
- <a name="world-news-optional"></a>Add geopolitics and economy feeds: [World news](configuration.md#world-news-optional)
- <a name="config-reference"></a><a name="changing-the-config"></a>Change settings: [Configuration](configuration.md)
- <a name="operations"></a><a name="backup-and-restore"></a>Logs, status, backup, problems: [Operations](operations.md)

## Upgrade

1. Read the notes below.
2. In your checkout, get the new code with `git pull --ff-only`, then build and copy it (the second command of [step 3](#from-source)).
3. Run only the first command of [step 4](#4-install-on-the-host). The next run of each timer uses the new version.
4. Enable timers that are new to you, e.g. `newsagent-watchdog.timer` and `newsagent-backup.timer` (step 5).

**From a version that used twitterapi.io (v0.9.1 or older), with `xsearch.enabled`:** twitterapi.io shut down on 2026-12-19. Add `SOCIALDATA_API_KEY` to `/etc/newsagent/secrets.env` *before* installing the new binary. Without it the config is invalid and no newsagent command runs, digests included. `config.json` stays as it is, and the saved read position is kept. Once the new version works, delete `TWITTERAPI_IO_KEY`.

**From v0.10.0 or older:** the config file was readable by everyone on the host. The new units no longer need that. Once they are installed and a poll has worked, make the file and its backups readable by root only:

```sh
sudo chmod 0600 /etc/newsagent/config.json*
```

If you changed `ExecStart=` in a drop-in, pass `-config ${CREDENTIALS_DIRECTORY}/config.json` there first. To go back to older units, first run `sudo chmod 0644 /etc/newsagent/config.json`: they can't read the file otherwise.

**With feedback on, from a version whose polls read the votes:** enable the [feedback timer](feedback.md#turn-it-on), or votes are no longer read.

## Moving from npm

newsagent can't score or send digests between removing the npm copy and installing the apt one, so pause it first:

```sh
sudo systemctl stop newsagent-poll.timer newsagent-digest.timer newsagent-hourly.timer
```

Remove the npm copy. Depending on how Node.js was installed, npm put its `claude` at `/usr/bin/claude` (where the apt package installs too) or at `/usr/local/bin/claude`. Both `ls` lines must say "No such file or directory", even if `npm` itself failed:

```sh
sudo npm uninstall -g @anthropic-ai/claude-code; ls -l /usr/bin/claude /usr/local/bin/claude
```

`llm.claude_path` must be unset, `claude` or `/usr/bin/claude`; an npm-era path would break every run. This prints the line if it is set:

```sh
sudo grep -n claude_path /etc/newsagent/config.json
```

Then run the key, install and check commands of [step 2](#2-install-the-claude-code-cli-on-the-host). Finally, turn newsagent back on and run one poll inside the services' sandbox:

```sh
sudo systemctl start newsagent-poll.timer newsagent-digest.timer newsagent-hourly.timer && sudo systemctl start newsagent-poll.service; sudo journalctl -u newsagent-poll -n 50 --no-pager
```

The log must show no `claude cli` errors (a `scored` line, if there were new items to score). Leave out `newsagent-hourly.timer` from both commands if hourly mode is off.
