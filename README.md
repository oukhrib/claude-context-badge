<p align="center">
  <img src="assets/icon-256.png" width="112" alt="Context Badge icon">
</p>

<h1 align="center">Context Badge for Claude</h1>

<p align="center">
  <b>See the context size and idle time of every Claude Code session, right in the Claude desktop app sidebar.</b><br>
  Know which sessions are getting big and which are about to lose their prompt cache, before you send the next message.
</p>

<p align="center">
  <a href="https://github.com/oukhrib/claude-context-badge/releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/oukhrib/claude-context-badge?label=release&color=3b82f6"></a>
  <img alt="macOS 13+" src="https://img.shields.io/badge/macOS-13%2B-111?logo=apple">
  <img alt="Linux x86_64 and arm64" src="https://img.shields.io/badge/Linux-x86__64%20%7C%20arm64-111?logo=linux&logoColor=white">
  <img alt="Windows x64 and ARM64" src="https://img.shields.io/badge/Windows-x64%20%7C%20ARM64-111">
  <a href="LICENSE"><img alt="MIT license" src="https://img.shields.io/badge/license-MIT-22c55e"></a>
</p>

<p align="center">
  <img src="docs/hero.png" alt="Claude desktop sidebar with a colored badge on each session showing its context size in tokens, its idle time on the hovered session, and a timer with the idle time on sessions whose prompt cache has expired">
</p>

## Why

Every message in a Claude Code session re-sends the whole conversation. Claude's **prompt cache** makes that cheap and fast, but only for a while after the last reply: an hour on a Claude subscription, 5 minutes with an API key (Claude Code's defaults). Come back to a large session after the cache has expired and the entire context is processed again at full price, which costs more and uses up your plan's limits faster. Claude Code can [compact an idle session](https://code.claude.com/docs/en/settings-reference#idlecompaction) before that happens, but by default only from 200k tokens, and only if your computer stays awake.

The Claude desktop app doesn't show how big a session's context is or how long it has been idle. **Context Badge** adds both to every session in the sidebar (the idle time when you hover it), and a timer with the idle time once its cache has expired, so you can decide at a glance whether to `/compact`, start a fresh session, or get back to it while the cache is still warm.

## What it saves

While a session's cache is warm, a message re-reads the conversation at a twentieth of the input price. Once the cache has expired, the same message writes the conversation to the cache again at twice the input price: up to 40 times as much for the same context. On a subscription, that comes out of your 5-hour and weekly limits.

**The most it costs to process an expired session's context again** (not compacted, at API prices, December 2026, one-hour cache):

| Context | Sonnet 5.5 | Opus 5.5 |
|---|---|---|
| 50k | $0.20 | $0.40 |
| 126k | $0.50 | $1.01 |
| 250k | $1.00 | $2.00 |
| 500k | $2.00 | $4.00 |

126k is the median context of a Claude Code request in a [University of Washington study](https://arxiv.org/abs/2606.30560) of 37 Claude Code users. Anthropic puts the average at [about $13 per developer per active day](https://code.claude.com/docs/en/costs), so one such message is up to 4% (Sonnet) or 8% (Opus) of an average day, and two of them (the next morning, after lunch) up to 8% or 16%.

That is when nothing of the session is still cached. In the author's logs, about 40k tokens at the start of a session usually still were, so the context cost about 25 times as much below 125k tokens and 36 times above 300k (174 returns in December 2026).

**Measured in real logs**: the share of usage that went to processing a conversation again after a pause.

| Who measured | Data | Share of usage |
|---|---|---|
| [University of Washington, TraceLab](https://arxiv.org/abs/2606.30560) (Jun 2026) | 37 Claude Code users, 2,676 sessions | up to 16% of cost: an upper bound, priced with the 5-minute cache |
| [Samuel Lawrentz](https://samuellawrentz.com/blog/claude-code-cache-cold-starts/) (Sep 2026) | 30 days, 134 sessions | about 13% of cost: 16 returns after an hour or more made 29% of all cache writes |
| [edubraqd](https://github.com/anthropics/claude-code/issues/94177) (Sep 2026) | 30 sessions, 3,203 requests | about 12% of cost: 19 returns made 43% of all cache writes |
| [CryptoPunk Dz2](https://dev.to/cryptopunk_dz2_bd054446a6/prompt-cache-after-idle-time-what-our-claude-code-and-codex-logs-show-1622) (Nov 2026) | 500 sessions (465 of them Claude Code), 71,393 requests | 8.5% saved by a new session instead, counting only returns to sessions over 300k |

The three individual analyses, all with the one-hour cache, average **11%**. At that rate, Anthropic's average developer ($150 to $250 a month at API prices) spends $17 to $28 a month on it; on a subscription it is about 12% more work before a limit. These are people who went looking for the cost in their own logs, mostly with large sessions. Nobody has published the figure for all users.

**What to do when the badge changes.** In a [controlled test](https://github.com/inevolin/claude-code-usage-analysis) (Nov 2026, Opus 5.5, a 97k-token session), continuing after the cache had expired used 9.8 times what a new session used for the same fix (measured with the 5-minute cache; its author works out 11 times for the one-hour cache). `/compact` before the break brought that down to 2.5 times, and `/clear` with a three-line note to about 1. Anthropic's own advice is the same: [`/clear` between tasks, `/compact` before a break](https://claude.com/blog/maximizing-the-value-of-your-claude-code-sessions).

- 🟠 **orange**, then 🔴 **red**: the cache of a large session expires within 30 minutes, then within 15. Reply, or `/compact` now, while it is still cheap.
- ⏱ **timer**: the cache has expired. Start a new session with a short note. In that test, `/compact` after the break cost as much as continuing.
- **the number**: the bigger the context, the more all of these cost.

**On Pro**, the same message takes five times the share of a limit that it takes on Max: [Max is 5 times Pro](https://claude.com/pricing), per 5 hours and per week.

> **The author's own numbers**, from 51 days of transcripts on Max 5x (44,445 requests, mostly Opus 5.5, median context 233k at a return): 246 messages into expired sessions cost 9.8% of all usage, $1.94 each at API prices, as much as 20 ordinary requests. In the first hour back after a break of 3 hours or more, 22% of usage was re-processing. Replaying the same days with the badge followed (a new session on the timer above 100k, nothing carried past 250k) uses 13% to 18% less. Priced at API rates, that usage tracked the plan meter at $1.70 per 1% of the 5-hour limit, which puts a Pro window near $34: one message into an expired 126k session is then about 1.5% of it on Sonnet 5.5 and 3% on Opus 5.5.

## Features

- **Context size per session**: the tokens in the conversation's latest turn (`290k`), read from Claude Code's own transcripts
- **Idle time per session**: how long since its last activity or reply (`38m`, `19h`, `2d`), shown when you hover over the session, and always once its cache has expired
- **Calm colors**: a session only changes color once it is both big and idle, so one you're working in stays blue; red is only for the largest ones, in the last 15 minutes before their cache expires
- **Your own color rules**: choose the context size and idle time where each color starts, in a small window; Claude's badges follow within seconds, no restart
- **Expired caches at a glance**: once a session's prompt cache has expired, its badge becomes a timer and how long ago you used it (`3h`, `2d`), in the color of Claude's own icons. The sessions that are still cheap to continue stand out, and an old one is easy to find. Context Badge reads each session's cache time (an hour or 5 minutes) from its transcript
- **Prompt box border**: the open session's prompt box gets a thin border in its badge's color after 30 idle minutes, and a gray one once its cache has expired; no text
- **Live**: updates every 30 seconds, when you switch back to Claude, and as you scroll or switch sessions. When Claude opens before Context Badge (both at login, say), the badges appear within seconds of Context Badge starting
- **Several Claude apps**: works with every Claude desktop app and data folder on the machine, including custom ones (`Claude-B`, …)
- **Survives Claude updates**: when Claude ships a new web build, the badge is added to it within seconds and shows from the next start
- **Updates itself, if you want**: turn on **Update Automatically** in the menu and new versions install by themselves
- **Menu bar app (macOS) and tray app (Windows, Linux)**: pause, color rules, updates, open at login, one-click uninstall
- **Private and local**: nothing about you or your sessions leaves your computer, and no titles, prompts or replies are read or served
- **One self-contained binary**: no Python, Node or other runtime to install

## Install

### macOS

Paste this in Terminal. It installs the latest release into Applications and opens it:

```bash
curl -fsSL https://github.com/oukhrib/claude-context-badge/releases/latest/download/ContextBadge.zip -o /tmp/cb.zip && ditto -x -k /tmp/cb.zip /Applications && open "/Applications/Context Badge.app"
```

If Claude is open, quit it (**⌘Q**) and open it again. That's it: Context Badge adds itself to your login items (macOS shows "Login Item Added") and its icon appears in the menu bar.

A reload (⌘R) isn't enough the first time: Claude keeps the start-up script it already loaded in memory, so the badge appears once Claude starts again. The menu tells you when that's needed.

You can also download **ContextBadge.zip** from [Releases](https://github.com/oukhrib/claude-context-badge/releases/latest) and open it. The app is signed but not yet notarized by Apple, so macOS blocks it the first time: open **System Settings → Privacy & Security** and click **Open Anyway** once.

Universal app for Apple silicon and Intel, macOS 13 Ventura or later.

### Linux

For the [official Claude desktop app for Linux](https://code.claude.com/docs/en/desktop-linux) (beta: Ubuntu 22.04+, Debian 12+, x86_64 or arm64):

```bash
curl -fsSL https://raw.githubusercontent.com/oukhrib/claude-context-badge/main/install.sh | bash
```

Or download `ctx-badge-linux-amd64` / `ctx-badge-linux-arm64` from [Releases](https://github.com/oukhrib/claude-context-badge/releases/latest) and run it with `install`. It adds **Context Badge** to your app menu and to autostart, and starts a tray icon. If Claude is open, quit it and open it again.

Tray icons show in KDE, Xfce, Cinnamon and Budgie, and in GNOME with the AppIndicator extension (on by default in Ubuntu).

### Windows

For Claude for Windows, on Windows 10 or 11:

1. Download the file for your PC from [Releases](https://github.com/oukhrib/claude-context-badge/releases/latest): `ContextBadge-windows-x64.exe` for Intel and AMD, `ContextBadge-windows-arm64.exe` for Snapdragon and other ARM PCs (**Settings → System → About** shows "x64-based" or "ARM-based processor"). Put it somewhere it can stay, such as Documents: it starts from there at login.
2. Open it. The program isn't signed yet, so Windows shows "Windows protected your PC": click **More info**, then **Run anyway**. Your browser may also ask whether to keep the file.
3. A pill icon appears by the clock (on Windows 11 it may be under the **^** arrow). If Claude is open, quit it completely (if Claude has an icon by the clock, right-click it and quit there) and open it again.

On Windows the badge goes into Claude's cache while Claude is closed, because Claude locks its cache while it runs. The menu says "Quit Claude to add the badge" when it's waiting for that.

## Colors

The color is the **lower** of the size level and the idle level. These are the defaults; you can change them in [Color Rules](#color-rules):

| Badge | Context size | Idle time | Meaning |
|---|---|---|---|
| 🔵 blue | < 50k | < 15 min | small, or in active use |
| 🟡 yellow | < 100k | 15–30 min | fine |
| 🟠 orange | < 250k | 30–45 min | large, and its cache expires within 30 minutes: consider `/compact` |
| 🔴 red | ≥ 250k | ≥ 45 min | very large, and its cache expires within 15 minutes: reply or `/compact` now |
| ⏱ timer and idle time | any | cache expired | the next message processes the whole context again at full price, unless Claude Code [compacted it](#faq) while you were away |

A 400k session you're actively working in stays blue. The same session left idle for 50 minutes turns red: its cache expires within 10 minutes. After that it shows a timer and the idle time, because the next message would re-process all 400k tokens, unless Claude Code compacted the session while you were away.

The size steps follow long-context tests, where models answer measurably worse as the context grows past about 100k tokens.

Idle time counts from the session's last activity or its last reply, whichever is later, so a session Claude is still working in doesn't look idle. The cache expires an hour after the last reply (5 minutes for a session on an API key; a minute or 30 seconds early, as the cache time starts with the request).

## The prompt box border

When the session you have open has been idle for 30 minutes (2½ with a 5-minute cache), its prompt box gets a thin border in its badge's color. Once its prompt cache has expired, the border turns gray, like the timer in the sidebar. It goes away as soon as the session is active again.

## The menu

<p align="center">
  <img src="docs/menu.png" width="540" alt="Context Badge menu bar menu with Pause Badge, Color Rules, Show Log, Open at Login, Update Automatically and Uninstall">
</p>

The macOS menu bar menu; the tray menu on Windows and Linux has the same items.

- **Pause / Resume Badge**: puts Claude's original file back, or adds the badge again
- **Color Rules…**: choose the context size and idle time where each color starts
- **Show Log**: what the helper did, for troubleshooting
- **Open at Login** (Start at Login in the tray): on by default
- **Update Automatically**: off by default; see [Updates](#updates)
- **Uninstall…**: puts Claude's original file back, removes all settings and, on macOS, moves the app to the Trash

## Updates

Turn on **Update Automatically** in the menu (version 1.2 and later). Context Badge then checks GitHub for a new version right away and every 6 hours, installs it and starts it again by itself, usually within a few seconds. When the new version has a new badge, the menu says "Reopen Claude to load the new badge". Turn it off in the same place at any time.

- **What it sends**: nothing about you, your computer or your sessions; it only downloads files from this repository's releases. While it's off, Context Badge makes no requests to the internet at all.
- **What it accepts**: only a newer version whose checksum is signed with the developer's Apple Developer ID certificate, on every platform. On macOS the app's own signature is checked too.
- **When it can't**: the menu says so and Show Log tells why, for example when the app is in a folder you can't write to. The version you have keeps running.

To update by hand, quit Context Badge and [install](#install) the new version over the old one. The command-line helper for macOS (`ctx-badge install`) has no menu and doesn't update itself.

## Color rules

<p align="center">
  <img src="docs/rules.png" width="560" alt="Color Rules window: a context size and an idle time for blue, yellow and orange, and red for anything above">
</p>

Choose **Color Rules…** in the menu (**⌘,** on macOS). Blue, yellow and orange each get a context size ("under 100k") and an idle time ("under 30 min"); anything above orange is red. Idle times go up to 60 minutes, how long Claude's prompt cache lasts. Click **Save** and the badges in Claude change within 30 seconds, or as soon as you click in Claude, without restarting it. **Defaults** puts back the values in the table above.

The rules are saved in `~/.claude-ctx-badge/color-rules.json`, which you can also write by hand (for example on a Linux desktop without a tray): `{"version": 2, "tokens": [50000, 100000, 250000], "minutes": [15, 30, 45]}`. `ctx-badge status` shows the rules in use.

To change more than the thresholds (colors, text, layout), run `ctx-badge edit`: it copies the built-in badge to `~/.claude-ctx-badge/badge.js` and opens it. Save, wait about 10 seconds, then quit and reopen Claude. Your own copy doesn't follow Color Rules or get later improvements to the built-in badge; to go back, delete it, or click **Use the built-in badge** in Color Rules (it keeps your file under another name).

## FAQ

**How do I see how many tokens a Claude Code session is using?**
Install Context Badge: every session in the Claude desktop sidebar then shows its current context size. The number is the session's latest turn as reported by Claude: input, cache reads, cache writes and output.

**What happens when Claude's prompt cache expires?**
Nothing visible in Claude, but unless the session was compacted, the next message processes the whole conversation again without the cache discount. For a session with hundreds of thousands of tokens, that one message costs much more than usual and counts more against your usage limits. The idle time on the badge tells you when that's about to happen, and the badge turns into a timer once it has.

**Doesn't Claude Code compact idle sessions by itself?**
Sometimes. On a subscription's one-hour cache, [idle compaction](https://code.claude.com/docs/en/settings-reference#idlecompaction) (on by default) replaces a conversation you've left for about an hour with a summary. By default that's only from 200k tokens, and only if your computer stays awake until then. Smaller sessions are processed again in full; `CLAUDE_CODE_IDLE_COMPACT_MIN_TOKENS` lowers the threshold, down to 100k. Context Badge can't see whether a summary is ready: it shows the size of the session's last turn, so your next message into a very large session with a timer may cost less than that size suggests.

**Should I `/compact` or start a new session?**
If the session is orange or red and you still need its history, `/compact` summarizes it into a much smaller context. If the task is done, start fresh. Context Badge only shows the numbers; the decision is yours.

**Can I change when a badge turns orange or red?**
Yes: menu → **Color Rules…** sets the context size and idle time for each color. For example, with a 1M-token context you may want orange to start at 500k instead of 100k. The badges follow within 30 seconds.

**How do I sort the sessions in the sidebar?**
Claude does that itself: open **Group and sort** on a section and choose **Sort by**: last updated, created or name. Each section has its own. If you have dragged a section's sessions into an order of your own, new activity no longer moves them until you choose a **Sort by** again.

**Does it work with the Claude Code CLI in the terminal?**
No. It decorates the session list of the Claude desktop app (Code tab). The CLI has no sidebar to add badges to.

**Does it send my data anywhere?**
No. A small helper on your computer reads token counts and timestamps from Claude Code's local files and serves them only to `127.0.0.1`. It never reads or serves session titles, prompts or replies. If you turn on **Update Automatically**, it also downloads new versions from GitHub, and sends nothing about you; otherwise it makes no requests to the internet.

**I installed it but don't see any numbers.**
Quit Claude (⌘Q) and open it again. A reload (⌘R) reuses the copy of Claude's start-up script that's already in memory, so the badge only appears once Claude starts again. The menu says "Badge on" once Claude is really showing it. On Windows, make sure Claude has really quit (also from its icon by the clock, if it has one): the badge is added while it's closed.

**Claude opened before Context Badge (at login, say). Do I need to reopen Claude?**
No. Until Context Badge answers, the badge in Claude asks it for data every 2 seconds (for Claude's first 3 minutes, then every 30), so the badges appear within seconds of Context Badge starting. Claude needs reopening only when an update it got as it started replaced every script carrying the badge; the menu then says "reopen Claude to show it".

**Will a Claude update break it?**
New Claude web builds are picked up automatically, whatever they name their files: Context Badge doesn't look for Claude's scripts by name, but by how they import each other (see How it works). The badge rides on Claude's most imported scripts and on up to 32 others that are likely to come through an update unchanged, so an update usually keeps some of them and the badges stay. When an update replaces all of them, Context Badge adds the badge to the new ones within a minute, and the badges are back the next time Claude starts (the menu says "reopen Claude to show it"). If Anthropic changes the sidebar's structure, or how Claude loads its scripts (for example, no longer from its web cache), the badges may stop appearing until Context Badge is updated (by itself, with [Update Automatically](#updates) on); Claude itself keeps working normally.

**Is this made by Anthropic?**
No. It's an unofficial community tool and isn't affiliated with or endorsed by Anthropic.

## How it works

```
~/.claude/projects/*/<session>.jsonl              token usage of each reply
<Claude data folder>/claude-code-sessions/…        sidebar session → transcript, last activity
        │
        ▼
Context Badge (menu bar / tray app, or `ctx-badge serve`)
  ├─ 127.0.0.1:47821  GET /badge                   {sessions: {id: {tokens, last}}, rules}
  │                   GET /rules                   the Color Rules window (needs a key only the menu has)
  └─ every 10 s: for each Claude data folder, finds scripts claude.ai runs as it starts (the ones most
     of its other scripts import, and up to 32 likely to come through an update unchanged) in Claude's
     Chromium disk cache and appends badge.js to them (the originals are backed up first)
        │
        ▼
Claude loads the cached scripts → the first one to run starts badge.js, which tags each sidebar row
and refreshes every 30 s (every 2 s until Context Badge first answers)
```

Claude's web assets are immutable, content-hashed files that Chromium serves from its local cache, so the appended badge runs with the app without any proxy, extension or debugging port. Claude downloads its page fresh at every start, and each web update renames most of its scripts, so Context Badge doesn't go by their names. claude.ai is a set of JavaScript modules that import each other, and the ones nearly all the others import run as it starts: Context Badge reads the imports of the scripts Claude ran last and puts the badge in the three most imported, whatever they're called and however an update splits the code. An update renames a script when its code changes or when a file it names is renamed, so most scripts get new names, but not all. Context Badge also puts the badge in up to 32 scripts Claude still uses that came through an earlier update unchanged, the likeliest to come through the next one; after an update that left fewer than 8 of those, also in the current build's scripts that name no other file, which get a new name only when their own code changes. When an update renames some of them, the badge still runs from the others; when it renames all of them, the badge is back the next time Claude starts. Scripts that got the badge before keep the current one while Claude still uses them, and get their original back once it hasn't for a week. Only scripts from Claude's own sites (claude.ai, claude.com, anthropic.com) are changed.

On macOS and Linux the cache is Chromium's "simple cache", whose index records when each file was last used: that's how Context Badge finds the scripts Claude ran last, and those it used since it got its current build. On Windows it's the older blockfile format, which keeps that time with each entry instead; Context Badge reads the whole cache once after each time Claude runs, and changes it only while Claude is closed. Restoring copies the backed-up originals back byte for byte.

## Uninstall

macOS: menu → **Uninstall…**. Linux: tray menu → **Uninstall…**. Windows: quit Claude, then tray menu → **Uninstall…**, and delete the .exe. Command line: `~/.claude-ctx-badge/ctx-badge uninstall`. Each puts Claude's original file back and removes all of Context Badge's files. Quit and reopen Claude afterwards to remove the badges.

## Command line

The same binary works without the menu bar:

```
ctx-badge status      which Claude folders were found, whether each is patched, the color rules
ctx-badge patch       add the badge now
ctx-badge restore     put Claude's original file back and pause
ctx-badge edit        change the badge's code (colors, text, layout)
ctx-badge serve       run the helper in the foreground
ctx-badge version     print the version
ctx-badge install     install for this user (starts at login)
ctx-badge uninstall   remove everything
```

On Windows, use the .exe in PowerShell, for example `.\ContextBadge-windows-x64.exe status | Out-String` (the `| Out-String` makes PowerShell wait for the output).

## Build from source

Needs Go 1.24+, and Xcode for the macOS app.

```bash
git clone https://github.com/oukhrib/claude-context-badge && cd claude-context-badge
./build.sh
```

This produces `dist/Context Badge.app`, `dist/ContextBadge.zip`, `dist/ctx-badge` (macOS command line), and `dist/ctx-badge-linux-amd64` / `-arm64` and `dist/ContextBadge-windows-x64.exe` / `-arm64.exe` (cross-compiled, no C toolchain needed). To sign with a Developer ID and notarize:

```bash
CODESIGN_ID="Developer ID Application: Your Name (TEAMID)" NOTARY_PROFILE=your-notarytool-profile ./build.sh
```

The icons are drawn by `assets/icon.swift` and `assets/tray.swift`; the README images are rendered from `docs/*.html` by `docs/render.sh`.

## License

[MIT](LICENSE). Claude is a trademark of Anthropic, PBC. This project is not affiliated with Anthropic.
