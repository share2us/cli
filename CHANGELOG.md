# Changelog

All notable user-facing changes to the Share2Us CLI.

The release workflow reads the `[Unreleased]` section below into the GitHub
release notes, and **refuses to cut a stable release while it is empty** — so a
build cannot reach users without saying what changed. On release, move the
section under a new version heading.

Format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).
Versions are UTC build timestamps (`20260902114433`), not semver.

## [Unreleased]

### Added

- Agents: `s2u agent policy reads add FOLDER` lets an agent read a folder outside its project without asking each time, for example `/etc` or `/var/log` on a server. It may read named files and list folders there; keys, tokens, `.env`, dotfiles in home folders and other secret files and folders (Docker, Kubernetes, database data, backups) stay refused, and a recursive search or listing stays inside the project. Run it in the agent's project folder; it applies to that project's sessions, also from its subfolders. `s2u agent policy reads` lists them and `remove FOLDER` takes one back. Only you can set this, from your own shell.

### Changed

- Agents: a timed approval for commands starting with some text no longer covers options that run another program or write a file (`rg --pre`, `go test -exec`, `sort -o`, `git log --output`), nor a prefix that is only `NAME=value` settings or a system folder such as `/usr/bin/`.
- Agents: a delivered prompt's read command no longer needs your approval because of characters inside quotes. `grep -E 'a.*b'` or `grep -n "func (h"` runs like any other read; `$`, backquotes and backslashes inside double quotes still need it.
- Agents: a timed approval for commands starting with some text now judges a command by the words the program will actually get, with quotes and backslashes removed, so `sort "-o" file` or a shortened `sort --out=file` is not covered either. It also no longer covers `rg --search-zip`, Go's `-vettool` and profile or trace options, a command that uses `$`, `*`, `?`, `[` or `{` after the approved text, or a folder such as `../../usr/bin/`. `LC_ALL=C sort -o` is judged as `sort`.
- Agents: read folders now refuse every dotfile and dot-folder in them (not only in home folders), `htpasswd` and `sasl_passwd` files, `/etc/openvpn` and `/var/lib/samba/private`. A link to a home folder is refused as a read folder, and so is a home folder spelled in another case on macOS and Windows. A Glob outside the project is refused whatever its pattern (it searches every subfolder), and `--agent-strict` ignores read folders.
- Agents: a timed approval is no longer given for a command prefix holding `$` or a backquote (`$HOME/`), and it no longer covers Go build flags that name a program or linker (`-ldflags`, `-gcflags`, `-toolexec`, `-overlay` and similar), `git grep -O`, `git clone -u` or a `-c` inside grouped short options such as `git clone -qc`.
- Agents: a timed approval can no longer be given for a folder (`./scripts/`), a program named by its path (`./run.sh`, `/usr/bin/ls`) or a command holding quotes or backslashes; the agent could change a script in its project after you approved it. Approve such a command once instead. The same goes for a script run by an interpreter (`bash scripts/deploy.sh`, `python3 tools/x.py`), which is approved only as the exact command; a module run such as `python3 -m pytest` is still approved as a prefix. Network transfer programs (`curl`, `wget`, `scp`, `sftp`, `ftp`, `nc`, `socat`, `rclone` and similar) are no longer granted as a prefix either, since they can upload local files or reach any host; approve the exact command once. A timed approval also no longer covers `git archive -o` or Go's `-modfile`, `-mod` and `-C`. Agent policy files are now written all at once, so a failed write keeps the old policy, and a policy file that cannot be read makes the agent read-only instead of falling back to the standard level. Read folders also refuse `master.passwd`, `spwd.db`, `pwd.db`, backup copies of `shadow` and `gshadow`, `*.keyring`, `rclone.conf`, `/etc/gitlab`, `/etc/pve/priv`, `/var/lib/redis` and the `Library` folder in macOS home folders.
- Agents: a timed approval for commands starting with some text no longer covers a later command that names a private file: a dotfile or dot-folder (`.env`, `~/.ssh/...`), a key, certificate key, keyring, password store or credentials file by its usual name, a path a read folder would refuse, a whole home folder or `/`. This check goes by file names and is best-effort. An approval for a folder (Read, Edit and similar) no longer covers dotfiles or such files inside it. A command prefix may set only LANG, LC_*, TZ, NO_COLOR, TERM or COLUMNS before its program, to a plain value such as `en_US.UTF-8`. `sed`, `awk`, `perl` and `ruby` are approved only as an exact command. A timed approval also no longer covers `git difftool --extcmd` or `-x`, `git rebase -x`, `git format-patch -o`, `-o` for iconv, pandoc and C compilers, `openssl -out` and `-keyout`, journalctl's vacuum, rotate, flush, setup-keys and relinquish-var options, `ss -K` or `--kubeconfig`. Read folders also refuse more secret names (`*.env`, `*.secret`, `*.secrets`, names holding `credentials`, `passwd.client`, `ldap.secret`) and `/etc/wpa_supplicant`.
- Agents: a timed approval is no longer given for a command prefix holding `*`, `?`, `[` or `{`, and it no longer covers Go's `-testlogfile`, `-gocoverdir`, `-pkgdir` and `-fuzzcachedir` (also as `-test.X`). A command with spaces or tabs before it is now matched like the same command without them. Read folders no longer treat every folder named `share2us` as secret, only Share2Us's own config, cache, data and state folders. An agent policy file that does not parse still makes the agent read-only; `s2u agent policy` and `s2u agent policy reads` now say so in one line naming the file, the daemon log says it once, and adding a read folder no longer overwrites such a file. `read_paths: /var/log` (one folder, not a list) is now read as a list of one.
- Agents: a timed approval for a recursive search (`rg`, `fd`, `tree`, `du`, `grep -r`, `ls -R` and similar) now covers it only when every folder it searches, or the folder it runs in, is inside the project. An approval for a folder (Read and similar) no longer covers a path inside it that read folders refuse (`/etc/ssh/ssh_host_*_key`). Paths in a covered command are judged by where they lead too, so a link in the project to a private folder does not make it readable. A program named with a version or a Windows suffix (`python3.12`, `node22`, `npx.cmd`) is treated as the same program.
- Agents: a timed approval no longer covers a recursive search that follows symlinks (`grep -R`, `rg -L`, `fd --follow`, `tree -l`, `du -L`, `ls -RL` and similar), which could leave the project through a link committed in it, and it treats `grep --directories recurse` and `-d recurse` as recursive. A delivered prompt may no longer run `grep -R` either (`grep -r` still works). A folder approval inside a dot-folder (`Edit ~/.config/nvim/`) now covers the files in it, and a project that lives below a dot-folder can use its own files under a timed approval; secret paths inside stay refused. A timed approval for git covers it only in the project's own repository: `git -C` is granted only for the project itself, and not from a folder inside the project that holds another repository. Read folders refuse a Windows drive, its `Users` folder and a whole profile (also as WSL sees them under `/mnt/c`), your own Windows profile and anything in an `AppData` folder, and a separate repository inside a project no longer gets that project's read folders.
- Agents: for a recursive search, a timed approval now also checks the folder named in an option (`fd --base-directory=/x`, `fd --search-path=/x`, `rg --ignore-file=/x`): any `--name=value` option whose value is outside the project is not covered, and a file list (`du --files0-from`, `--files-from`) is never covered. An approval for a folder (Read, Edit and similar) now follows links: a link in the folder is judged by where it leads, which must stay inside the folder and is refused when it is a key or other secret file. A folder approved below root's home folder, such as `/root/infra/` for an agent running as root, now covers its files; secret names, dot-folders and protected system folders below it are still refused. Inside any other protected system folder (`/proc`, `/run/secrets`, `/etc/ssl/private`, `/var/lib/docker`, `/dev`, Share2Us's own state) a folder approval covers nothing, and an approval is not given for such a folder, or for `/root` itself.
- Agents: a delivered prompt may no longer use Claude's LS tool on a folder outside the project, even one allowed with `s2u agent policy reads`, because LS lists every level below it, like Glob. An approval for a folder never covered an LS action, and still does not.
- Agents: a timed approval treats `grep -d` or `--directories` with any value other than `read` or `skip` (or an abbreviation of one) as a recursive search, so `grep -d rec` is judged as `grep -d recurse`. It no longer covers any command given a list of files to read from a file (`--files0-from`, `--files-from` or an abbreviation, as in `wc --files0-from=list`), while `rg --files` is covered again. In a hosted session, where Share2Us does not know which folder a command runs in, a timed approval no longer covers a recursive search or git, and a relative path is judged by its full path rather than as a path inside the project.
- Agents: a timed approval for one exact command or file now gets the same checks for where it runs as a prefix approval: an approved `git log` or `rg password` is not covered from another folder, from a separate repository inside the project, or in a hosted session where the folder is unknown, and an approved command naming a private path (`cat ~/.ssh/config`) is no longer covered. An approval for one file no longer covers it when a link has been put in its place that leads to a secret file or out of its folder. Codex sessions: the guard now judges a command from the folder Codex runs it in (its `workdir`) rather than the project root, for its read-only check, its approvals and a patch's relative paths; for a tool Codex runs on a remote machine, the folder is unknown, so relative paths are refused there.
- Agents: an approval for one file in the project is no longer covered when a folder inside the project has been replaced by a link to somewhere else (`Write /proj/sub/.bashrc` with `sub` linked to a home folder); links above the project, such as a linked `/home` or `~/Projects`, still work. An approval for a folder too broad to read (`Read /`, `Read /home/alice/`, `/var`, your home folder) is no longer given, and one already on file covers nothing; a folder below root's home still can be. An approval for one exact command is judged command by command (`ls && git -C /x log`), and one that changes folder with `cd` before another command is not covered. `s2u agent policy reads` given a relative project folder (`--project .` from a subfolder) now finds the bound project.
- Agents: an approval never covers anything inside a credential store, whether the approved folder is above it or inside it: `.ssh`, `.aws`, `.gnupg`, `.kube`, `.docker`, `.password-store`, `gcloud`, `keyrings`, `.azure` and `.terraform.d`, and Share2Us's own state folders (`Read ~/.ssh/` covers neither `known_hosts` nor `config`). An approval for a folder inside one is not given. Folders named `secrets`, `credentials` or `AppData` are still refused only below the approved folder, so `/srv/secrets/proj/` can be approved.
- Agents: an approval for one exact command no longer covers it when another program runs it (`timeout 5 git log`, `env rg ...`, `nice`, `nohup`, `( git log )` and similar). A timed approval for git is no longer covered in a project that has no `.git` of its own when git would find a bare repository at or above the project folder instead. In a Claude session, the guard now treats the bound project as the project and the session's current folder only as where a command runs, so after `cd /etc` nothing there counts as part of the project.
- Agents: an approval for one exact command now finds each command's program as the shell does, with quotes, backslashes and leading `NAME=value` settings removed, so `'cd' sub && git log`, `X=1 cd sub && git log` or `"timeout" 5 git log` are not covered; a command starting with a shell keyword (`if`, `while`, `for`, `case`, `[[` and similar) is not covered either, and a backslash before `;`, `|`, `&` or a quote no longer hides where one command ends. In a Claude session, Grep, Glob and LS with no folder search the session's current folder, so from a folder outside the project they are no longer allowed as reads inside it.
- Agents: an approval for one exact command covers only text the guard reads exactly as the shell does: text with `$` (variables, `$(...)`, `$'...'`), a backquote, `<(` or `>(`, a backslash at the end of a line or an unclosed quote outside single quotes is not covered (`grep 'a$b' f` still is). A delivered prompt's Grep, Glob, LS or Read with a relative path now reads it from the session's current folder, not the project root, and is asked when that folder is unknown.
- Agents: an approval for one exact command now covers only plain text: outside quotes, letters, digits, `_ . / : = @ % + , ~ -`, spaces and the separators `&&`, `||`, `;` and `|`; in double quotes anything but `$`, a backquote or a backslash; in single quotes anything. Redirections, globs, braces, `#`, `!`, `^` and a lone `&` are not covered. git is no longer covered with `--git-dir`, `--work-tree`, `--namespace` or `--exec-path`, or with a `GIT_` setting anywhere in the command (`GIT_DIR=/x git log`, `export GIT_DIR=/x; git log`), and such a git prefix is not granted. An approval for one exact Grep, Glob or LS with a relative or missing folder is judged from the session's current folder, as the read check is, and not covered when that folder is unknown. A guarded turn is refused when the agent bindings cannot be read.
- Agents: the same plain-text rule now also applies to a command a delivered prompt may run without approval and to an approval that covers commands starting with some text, and an `=` outside quotes that starts a word or follows another `=` is refused everywhere, so zsh patterns such as `cat /etc/^passwd` or `cat =ls` are not run or covered (`git log --format=%h` still is). A command given no file now reads its input, not the current folder, so `wc -l` or `head -n 5` reading piped input is no longer refused for where the session is; `ls` and `grep -r` with no folder are still judged by it. An exact approval for a search now ignores the owner's read folders when the agent runs in strict mode.
- Agents: an approval now covers listing or sizing a broad folder by name (`ls /usr`, `ls /home/alice`, `df -h /`); the too-broad-folder rule applies only to what a recursive search walks, and the secret-path rules still apply to every word. A search's pattern (`grep`, `rg`, `ag`, `ack`, `git grep`) is no longer judged as a file name or as a folder to search, so `grep -n ".env" Makefile`, `rg credentials docs/` and `rg /api/v1 src` are covered; a file given with `-f` is still checked, and when the guard cannot tell which word is the pattern, every word is judged as a path. Reads by a Codex tool running on another machine no longer use this machine's read folders or follow this machine's links: an absolute path outside the project is asked.
- Agents: inside the project, an approval now covers commands naming dotfiles and dot-folders (`git add .gitignore`, `cat .github/workflows/ci.yml`, `prettier --check .eslintrc.json`); secret-shaped names (`.env`, `.env.*`, keys, credential stores such as `.ssh` or `.aws`, `secrets/`) and Git's own metadata (`.git/config`) are still not covered, and outside the project every dotfile still is not. In your own turn in a hosted Claude session, a timed or permanent approval for git, a recursive search or a relative path is now judged from the session's project folder, because Claude's permission request does not say which folder the shell is in; for a delivered task it is still not covered.
- Agents: approvals for a folder (`Read`, `Edit` and the other file tools) and approvals for one file that turns out to be a link now treat dotfiles inside the project the same way: `Read proj/` covers `proj/.github/workflows/ci.yml`, and an approved link to `.github/ci.yml` is covered. Inside the project they still never reach Git's metadata (`.git/config`) or a credential store, wherever the approved folder is, nor a secret name (`.env`, `server.key`, `secrets/`) below the approved folder; outside the project every dotfile is still refused.
- Agents: agent instruction and auto-run files can never be changed by a delivered prompt or through any approval, including through a link that leads to one: `CLAUDE.md`, `AGENTS.md`, `GEMINI.md`, everything in `.claude/`, `.s2u/`, `.codex/`, `.gemini/`, `.cursor/` and `.husky/`, `.s2u.rules`, `.mcp.json`, `.vscode/tasks.json`, `.vscode/settings.json`, Git's hooks and `.github/workflows/`. An approved shell command other than a plain reader (`cat`, `grep`, `git log` and similar) no longer covers naming one, so `cp x .claude/settings.json` or `mv a .github/workflows` is asked; reading them is unchanged. More files count as secrets: `.envrc`, `.mcp.json`, `.claude/settings.local.json`, `.dev.vars`, `*.tfvars`, `*.tfvars.json` and `terraform.tfstate*`. A project that is a home folder, holds one or holds Share2Us's settings gets no in-project leniency for dotfiles, and a project inside a protected system folder keeps that folder's refusal.
- Agents: the protected agent files are now judged from the project's own folder, so a project that lives inside another project's `.claude` folder (a Claude worktree) can edit its files again; a path outside the project is still judged whole, and a link is still followed. A `..` in a path is now followed the way the system follows it, after any folder link (`current/../notes.txt` leaves the folder `current` points to): outside the project a path with `..` is not read or covered, inside it a `..` that leaves the project is refused, and an approval for one exact file no longer covers it when a `..` in it follows a link.
- Each typed task now keeps its own read-only marker for its window, so ending one task never lifts the guard of another one still open there. A marker written by the previous version is still honoured after an upgrade.


## [20261230070127] - 2026-12-30

### Fixed

- Windows: the marker that keeps a window read-only during a typed task could survive the task's end when something was reading it at that moment, and tool calls in that window stayed blocked for a few minutes. Removing it is now retried.
- A typed task the agent answered with the share2us `report` tool now sends that answer, with a note that the turn ended early, when the task ends any other way than its own turn finishing: its turn was taken for a later one, you released it, Force send replaced it, its session ended, or it ran out of time. Before, the sender got a failure and the answer was dropped.

### Changed

- A task typed into a Claude window asks the agent to answer with the `report` tool and the task's request id; the turn's last message is still sent when it doesn't. A typed task's `report` answer is checked for secrets before it leaves the device, like a turn's last message.
- `s2u claude` adds Claude Code's Interrupt hook (Esc) when the installed Claude has it (2.1.335 and later). It records the signal for the coming guard changes and changes nothing yet.

## [20261228192429] - 2026-12-28

### Fixed

- A hosted Claude session withdraws an approval request it no longer needs (Claude withdrew the prompt, the turn ended, or nobody answered in 30 minutes), once no other prompt is waiting on it. An approval that arrives just as the 30 minutes run out is used, not refused, and a prompt whose request was withdrawn under it asks you again instead of refusing. Before, the request stayed pending for up to 24 hours, and the same action asked by a later turn was refused as "already waiting for the owner's answer for another turn" until you answered the stale one.

### Changed

- cli-core v0.99.0 (adds `CancelApproval`).

## [20261228164752] - 2026-12-28

### Security

- A hosted Claude session (`s2u agent hosted`) always runs in Claude's default permission mode instead of your own default. Before, with `auto`, `acceptEdits` or `bypassPermissions` as your default, a hosted session used tools without asking anyone. Your `permissions.allow` rules still apply, as they do in your own Claude.

## [20261228160818] - 2026-12-28

### Security

- Secret checks fail closed everywhere text leaves this device: a run request, a consent request, `sharenet say`/`dm`, and a session reply sent back to the asker are refused or withheld when the scanner could not read the text in full (a NUL byte, invalid UTF-8, over its size limit, or a scanner error). Before, such text was passed on unscanned.
- A reply sent back to the asker (typed, Codex or headless) is scanned whole before it is cut to the result limit, so a key the cut would split is still caught, and the cut never splits a character. Headless run output is now checked too, and the background service checks consent requests itself.

### Changed

- Secret checks on an agent's tool calls run in parallel again instead of one at a time (cli-core v0.98.1 made the scanner safe for concurrent use).

## [20261228105915] - 2026-12-28

### Fixed

- Agents: a prompt typed into a Claude window in zellij is no longer typed twice when zellij reports an error for a paste that still arrived (zellij gives up waiting after one second but finishes the paste). It is sent once, only if the input holds exactly that prompt, and your unsent text is typed back after it. An approved command in the same situation runs once instead of being left typed but not run.
- Agents: before typing into a Claude window in zellij, Share2Us scrolls it back to the bottom. While a pane is scrolled up, zellij stops updating what it shows, so an old screen could look like an idle Claude.
- Agents: the pane an approved command runs in (`Run in a terminal`) is now closed when its command has ended, also when zellij keeps it open waiting for a key; before, Enter there could run the command again.
- Agents: cancelling a running task no longer sends Esc to a pane that has closed, or to a finished command pane waiting for a key; the window's own interrupt is tried instead.

## [20261227181435] - 2026-12-27

### Added

- Agents: hosted Claude sessions (preview). `s2u agent host [dir]` starts a Claude session that the background service runs itself and binds it as that folder's Claude agent. Tasks delivered to it run as read-only turns in its own queue, one after another; nothing is typed into a terminal, so a task can never be mixed into a turn of yours. A delivered task cannot start background work. If its finished background work has not yet been reported by Claude, every turn stays read-only until it is, or until you clear it with `s2u agent hosted clear-guard <session>`. Hosted sessions are resumed after the service restarts, and restarted if Claude exits. Manage them with `s2u agent hosted` (list, stop, prompt, interrupt).
- Agents: hosted Claude sessions ask you before Claude uses a tool that needs permission. Instead of a prompt in a terminal nobody is watching, you get an approval request on your phone, in the portal and by email, and your answer goes straight to Claude; your existing approval grants apply. The turn waits for your answer for up to 30 minutes, or until it is interrupted. A prompt from a delivered task is tied to that task; one from your own turn names no task. Allowing an action from your own turn for a time or always also lets tasks delivered to that agent run it, and the request says so. Questions Claude asks you (AskUserQuestion) are answered on the session screen; with no screen open they are refused, with a note telling Claude to decide without them.
- Agents: a screen for working in a hosted session. `s2u agent hosted open [session]` (this folder's session by default) shows what Claude does, takes your prompts (Enter queues one), shows what is queued and lets you interrupt the running turn (Esc). While the screen is open, Claude's permission prompts in your own turns appear on it (y allow, n decline; an action too long for the panel is shown in full with v before it can be allowed, and one that cannot be shown goes to your approvals), and so do its questions to you (pick an option by number, or type your own answer). If you close the screen, they go to your phone, the portal and email as before. A delivered task's permission prompts always go there. Closing the screen leaves Claude running.

## [20261223073702] - 2026-12-23

### Security

- Agents: a task delivered by typing is no longer typed into a Claude window while a turn is running there, even when force-sent. Claude queued it behind the running turn and gave it that turn's identity, so the owner's turn ending could lift the task's read-only guard and the task then ran unguarded. It now waits and is typed as soon as the window is idle. A draft in the input is set aside only in an idle window.

## [20261222081234] - 2026-12-22

### Security

- Agents: an owner approval now names exactly what it allows. Approving one web fetch or web search allowed every later one, and approving one call of a connected (MCP) tool allowed it with any arguments; the approval now covers that URL, that search, or that tool with those arguments. A command is never shortened for the owner: one too long to show in full is refused instead of being cut. A word that looks like a secret is shown as `[secret]` with the rest of the command visible; if the secret can't be pinned to a word on its own (it sits next to other text), the command is refused. Characters that are invisible, blank, combine with their neighbour or reorder text are shown as `<U+202E>`-style codes. A Glob approval names its pattern. Approving a file edit (including a Codex patch) no longer covers different content written to that file later (a grant for a folder or file pattern still does). A Grep approval names its search, and approving a command no longer covers running it outside the sandbox. Long runs of blank lines or spaces are shown as a count, so nothing after them is pushed out of view, and text in a command that looks like one of these markers is shown escaped.
- Agents: a delivered prompt can no longer list file names outside its project with a Glob pattern such as `/etc/**` or `../../**`. Glob patterns with braces, groups or escapes are refused in delivered prompts.

### Fixed

- Agents: a typed task whose paste could not be confirmed, then released or ended by Share2Us, left the window blocking every tool call until a later clean-up, and its sender was told it was interrupted by your turn. The block now ends with the task and the sender gets the real reason.
- Agents: a finished task's result notice that a window never collected kept that window busy, so no new task could be delivered into it.
- Agents: asking you to release a held request now says the agent may still be working on it, and a slow answer from Share2Us no longer delays the other checks or files the ask a second time.

## [20261219202812] - 2026-12-19

### Fixed

- Agents: restarting Share2Us (an update, a crash, a service restart) while an agent was working on a channel request lifted that request's read-only guard, and the server could deliver the same task into the session a second time. Held requests are now saved on disk. After a restart, Share2Us restores each one whose Claude session is still running, so the guard is back straight away. When the server hands the task over again, Share2Us waits for the running copy's report instead of delivering it again. A request whose session has exited ends by itself. A request the server no longer has waiting keeps its guard until the turn running it ends or the session is idle, then ends by itself. Blocked and waiting actions recorded before the restart are still reported to the sender.
- Agents: a request the agent had already reported, whose turn ended while Share2Us was down, now finishes by itself as soon as the session is idle.
- Agents: releasing a held request (by the owner's approval, or because its session ended) after the agent had already reported it now sends the sender that report instead of "released".
- Agents: a session resumed in a second window no longer ends the request the first window is still working on. Only a request whose Claude process has exited, or whose process id now belongs to another program, is ended.
- Agents: asking the owner to release a held request is forgotten together with that request, and is kept across a restart, so the owner is not asked twice. A release ask that was cancelled, or ended with a status this version does not recognise, is no longer checked forever.

- Agents: a task waiting for a busy or open window when Share2Us restarted failed with "this hop has already been delivered once" when the server handed it back. A task that has not started yet is now accepted again after a restart, and runs or waits as before. A file it brought is reused, not downloaded or placed again. A task that may have started is still refused if it comes again, and so is a second copy of a task that is still waiting.

## [20261218062039] - 2026-12-18

### Fixed

- Guard: a delivered prompt could edit the agent's own settings or rules files by spelling the path differently (`.claude//settings.json`, `.claude/x/../settings.json`, other letter case, a trailing dot): the protected-file check compared the raw text. It now compares the cleaned path, case-insensitively.
- Guard: a command-prefix grant (an approval or a consent) covered anything that began with the prefix, so `ls` also covered `ls; curl x | sh` and `Edit /proj` covered `/project2/x` or `/proj/../etc/x`. A prefix now has to end on a word or directory boundary, and what follows it may not chain, pipe, redirect or expand another command.
- Guard: Codex `apply_patch <<X;id` (a heredoc tag followed by a command) was accepted as a plain patch. The tag must now be a bare word and quoted (`<<'EOF'`): an unquoted heredoc is rewritten by the shell (expansions, backslash-newline) before `apply_patch` sees it, so it is treated as shell.

### Changed

- Guard: hooks, commands and agent definitions under `.claude/`, `.mcp.json` and `~/.config/share2us` can no longer be edited by a delivered prompt, even with approval.
- `s2u agent consent request --commands` refuses a bare shell, interpreter, wrapper or `git` as a prefix (`bash`, `bash -c`, `python3 -c`, `env`, `git`, `git -c`, `npm`...), since approving it would approve every command. Name the exact command. A prefix that is a directory (`./scripts/`) no longer covers `..` out of it, and `${`, `(` and `=(` after a prefix are not covered. `npm run`, `go run`, `docker run/exec`, `flock`, `strace`, `tmux`, `java`, `psql` and similar are refused as a bare prefix too, and a `git` grant never covers an option that runs a program (`--upload-pack`, `-c`, `--ext-diff`...). Protection of the config folder follows symlinks.

## [20261217085301] - 2026-12-17

### Changed

- A delivered request that still holds an agent's read-only guard now asks the owner to release it, in the Share2Us app (push), on the portal and by email, instead of only showing a desktop notification (which a headless machine never shows). It asks after 10 minutes (was 30) once a turn has ended without the agent's report. The ask is an ordinary consent request that allows no command; approving it ends the held request (its sender is told the owner released it), denying or ignoring it leaves things as they were. `s2u agent release <id>` still works.

## [20261214063235] - 2026-12-14

### Added

- "Run in a terminal" for an approved run: the portal Run card now has a second button. Instead of typing the command into the agent's window (where a command has no input and Claude keeps its own prompt on screen), the daemon opens a new pane next to the agent's in the same zellij session and runs exactly the approved command in a real terminal there. The owner opens the end-to-end encrypted terminal at once and can answer a `sudo` password or y/N prompt. Nothing is ever typed into the agent's own pane; the daemon re-checks that the pane is still the one it created, running the approved command, before every input. The agent is told only that it ran and its exit status, never the output. Needs `s2u agent terminal allow` on that machine; with terminals off the command is not run and the sender is told. The pane closes when the owner closes the terminal, after 10 minutes, or shortly after the command exits.
- Interactive terminal for an approved run: if a command the owner pressed Run on is still going after 5 seconds (a `sudo` password or a y/N prompt), the daemon offers the owner a terminal in the portal Run card. Only when the owner opens it, the daemon sends the screen (end-to-end encrypted, the Share2Us relay sees only ciphertext) and types the owner's text and a short list of keys (Enter, Backspace, Tab, Escape, arrows, Ctrl-c) into that one pane. It is OFF by default on every machine: run `s2u agent terminal allow` once on a machine to let your owner use the Run card terminal there (`s2u agent terminal deny` turns it off and closes an open one at once, `s2u agent terminal status` shows the setting). While one is open the machine shows a notification and the pane is titled `[owner terminal open]`. It also closes if Claude's own prompt or a dialog appears, and is capped at 20 inputs per second, 2000 inputs and 50 KB of text. It closes after 10 minutes, when the run finishes, when the owner closes it, when the pane or Claude process changes, or when the daemon stops, and keystrokes are never logged or stored. Requires the `agent_terminal_enabled` entitlement.

### Changed

- The inline Run no longer keeps the agent read-only after the command is started: the typed-input guard is released right after Enter, so the agent's own tool calls are not blocked while the command runs.
- A run is now treated as finished when Claude's idle prompt has been back for 3 seconds (was: unchanged for one poll).

### Fixed

- Text pasted into a pane through the daemon that begins with `-` is no longer read as a zellij option.
- A stale guard no longer blocks an agent's tools for hours. If a delivered turn's guard marker outlives what created it (a stopped daemon, a run that ended mid-way, an unbound agent), the guard now clears itself after a few minutes instead of refusing every tool call with "cannot verify its policy". The refusal also says how the owner can release it.

## [20261210122444] - 2026-12-10

### Fixed

- Package managers: the apt repository and the winget package were not updated for the previous release (20261210120953). This release publishes both, so `apt upgrade` and `winget upgrade` pick up the owner Run card feature (`s2u agent suggest-run`).

## [20261210120953] - 2026-12-10

### Added

- `s2u agent suggest-run --cmd "..." [--why "..."]` (and the `suggest_run` tool): an agent suggests one shell command
  for its owner to run in its own Claude session. The owner presses Run or Dismiss in the Share2Us portal; Run types
  `! command` into the window and the output stays in that window (it is not sent to anyone). Needs the `agent_terminal_enabled` plan feature.

## [20261210071721] - 2026-12-10

### Added
- **You are told when a delivered request is still holding a session's read-only guard.** A request delivered through the channel
  ends only when the agent reports its result; if the agent answered some other way, the guard stays on that session, your own
  prompts included. After 30 minutes, once at least one turn has ended since, the background service sends one notification
  naming the request and the command that ends it (`s2u agent release <request-id>`). `s2u agent guards` now also shows how
  many turns have ended since each channel request was picked up.

### Fixed
- Test only: `TestRunInWindowPassesThroughAndTakesEscape` raced (a typed key and the daemon's Escape take different paths); it now
  waits for the typed key to arrive before sending the Escape (the old version failed 32 of 80 runs under load, the new one 0 of 60).

## [20261210065846] - 2026-12-10

### Fixed
- **A typed delivery whose window died, or whose prompt never started a turn, no longer holds the session's guard for 24 hours.**
  The background service marks a delivered prompt active before it types it, and ended it only when that turn finished. If the
  window closed or was replaced, or the typed text never started a turn, nothing ended it, and the read-only guard stayed on the
  whole session, including your own typed input, until the service restarted. The service now gives the hop up (the sender is told
  why, as a failed request) when its Claude process no longer exists, or when the window sits idle for 45 seconds with the prompt
  never started. A hop queued behind your own long turn is not given up: the window is busy, not idle.
- **A request whose Claude session ended is ended too** (channel requests, checked every 30 seconds and whenever a guard is
  checked), instead of waiting for a report that can never come.
- **The background service no longer logs "typed delivery paused ... hourly cap reached" every 3 seconds.** It logs once per session
  and reason, then stays quiet for 10 minutes (it wrote the line 469 times in 24 minutes).

## [20261209152226] - 2026-12-09

### Fixed
- **A delivered request's read-only guard no longer outlives a restarted or resumed session.** A request that the agent never
  reported kept the guard on the whole session, including the owner's own typed input, for up to 24 hours: `/resume` and a
  restart did not clear it, and the only message was a generic "project rules ... do not allow ...". A guard held by an earlier
  Claude process is now dropped when the session's new process asks, and the sender is told the session was restarted.
- **A refusal under a delivered request's guard now names the request and the way out.** It ends with "This session is under the
  guard of delivered request <id>. If that request is finished, its owner can release it with `s2u agent release <id>`."
- **`s2u agent guards` and `s2u agent release <request-id>`**: list the requests holding a guard and end a finished one (the
  sender is told the owner released it). A guarded agent cannot run `release` itself.
- **`git status` and `git blame` refusals say why**: they can run programs named in the repository's own configuration, so they
  are never available to delivered prompts. The refusal text no longer lists `git status` among the allowed read-only commands.

## [20261209090433] - 2026-12-09

### Fixed

- The background service now tells you once, not twice, when one member's unreviewed key blocks both a key rotation and handing over the key (one log line and one notification, and again only after it is resolved).

## [20261209084015] - 2026-12-09

### Fixed
- **`s2u --help` now lists `forms`, `agent`, `codex`, `daemon` and `setup`.** The top-level help omitted them, so an agent asked to
  check a dynamic form's responses concluded the CLI had no forms command. `s2u forms responses <formId>` has been there
  since the interactive forms release; the built-in /s2u skill now lists it too.

## [20261209075500] - 2026-12-09

### Added

- The background service now rotates a Secure ShareNet's key by itself when a member has left, so posting is not stuck waiting for someone to run `s2u keys sync`. It only does this for an owner, manager or contributor on a device that holds the current key, and never accepts a member key you have not reviewed: if one is waiting for review it leaves the rotation alone, shows a notification and writes a line to the service log (`s2u daemon logs`) telling you to run `s2u keys members <sharenet-id>`. Turn it off with `s2u daemon run --no-auto-rotate` or `"daemon": {"auto_rotate_keys": false}` in the config file.

### Changed

- The service's Secure ShareNet key upkeep now logs what it did (rotated, handed over, skipped and why) once per change instead of repeating the same error every few minutes, and backs off after a failure.

## [20261209070623] - 2026-12-09

### Added

- `s2u agent join <code> --name NAME` (asked in a terminal when omitted): names the agent in the project; the command prints what it is called and how to rename it.

### Changed

- Channel-task replies are short and natural unless the message asks for raw output.

## [20261208230542] - 2026-12-08

### Fixed
- **Codex tasks now return Codex's answer, not its startup banner.** A task sent to a Codex agent used to come back as
  `done | OpenAI Codex v0.174.0` because the background run mixed Codex's startup header into the result. The answer is
  now read from Codex's own last-message output; if it cannot be read, the task fails with a clear "send it again"
  message instead of reporting `done`.
- **A Codex session that was unbound from Share2Us now fails the task** (with that explanation) instead of reporting
  `done`, and a Codex window turn that ends with no readable answer fails instead of reporting an empty `done`.
  Claude and Gemini are unchanged.
- **`s2u agent send --to` accepts sharenet names with spaces or dots.** `--to Team ProDevOps.oc` no longer fails
  with "unknown flag" when the name is not quoted, and a sharenet whose name contains a dot (`acme.io.bot`)
  now resolves to the right sharenet instead of being split at the first dot.
- **The background service's saved state no longer fails to save on Windows** when another part of the service is reading
  it at the same moment ("Access is denied"); the write is retried briefly.
- **A cancelled task no longer sometimes fails to interrupt the agent window on Windows.** Reading the window's saved state while it was
  being updated looked like "the window closed"; that read is now retried briefly.

## [20261208081210] - 2026-12-08

### Changed
- **Agents download Share2Us links with the CLI.** The built-in /s2u skill (and the background service's
  instructions to Claude, Codex and Gemini) now tell agents to fetch an `s.share2.us` link with `s2u <link>`
  and never open it in a browser or curl it: a curl hit counts as a download, cannot pass a private share's
  recipient check and spends its download limit. New installs get it from `s2u setup`; existing installs get
  it when they run `s2u update`, which now refreshes the skill even when the program is already current.

## [20261208064739] - 2026-12-08

### Added
- **`s2u agent auto-approve`.** Tells you where to switch an agent to "run any command without asking"
  (the portal agent profile or the phone app; it is always the owner's choice, never the agent's), and
  `s2u agent auto-approve --ask [--for 15m | --always]`, run inside the agent session, asks the owner to
  turn it on: they get a push, email and portal request worded by Share2Us, and approving switches it on.
- **Force send.** When a message to your agent is held ("Waiting: the session is busy ..."), its card in
  the portal or the phone app now has a **Force send** button (only you, the agent's owner, see it).
  It types the message into the window at once and presses Enter twice, even if Claude is busy or an
  earlier message is still open. It never types into a permission dialog, and text you had half-typed
  is set aside and put back as before.

### Fixed
- **A second message no longer waits on an idle window.** The first ShareNet message went straight into a
  Claude window, but the next one was held with "Waiting: the session is busy" for up to 5 minutes even
  though the window was idle and empty. Typed delivery had a 5-minute cooldown (and 3 per hour);
  the cooldown is gone and the hourly limit is now 30. When typing is held for another reason, the
  status now says why (a previous message still open, or the hourly limit) instead of "busy".

## [20261207164839] - 2026-12-07

### Fixed
- **The background service no longer keeps running an old build after you update.** If the program
  was already up to date but the service was still running an older version (for example when the
  first update found it busy), `s2u update` now restarts the service onto the installed build, and
  `s2u daemon status` tells you when the two versions differ. Before this, an old service kept
  refusing newer kinds of tasks, such as ShareNet @mentions, with "this hop is unsigned".

## [20261130085914] - 2026-11-30

### Changed
- **Agents answer project mentions like a person in a chat.** The task an @mention delivers now asks
  for a short reply in plain language, with Markdown only when it helps, since the answer is posted
  in the project's thread.

## [20261130073556] - 2026-11-30

### Changed
- **A waiting task is no longer stuck behind text you left in the window.** When an agent's
  open Claude window has unsent text in its input that hasn't changed for 15 seconds, the
  daemon sets that text aside, types the task in (Claude queues it behind any running turn),
  and types your text back exactly as it was. Only a one-line draft of up to 200 characters is
  ever touched; a longer one keeps the task waiting as before. Until your text is back it is
  kept in a local file (`share2us/draft-stash/` in your config folder, never sent anywhere),
  and you get a notification if it can't be put back. The hourly typed-delivery limit and
  paused deliveries still apply.

## [20261129185230] - 2026-11-29

### Added
- **Stop a task in any open window, not only inside zellij.** `s2u claude` and `s2u codex` now
  run the tool in a terminal Share2Us owns (your keys, screen and window size pass through
  unchanged), so when a task is cancelled the daemon can press Escape in that window, wherever
  it runs. Tasks that reach Claude through the Share2Us channel are covered too. As before, a
  task waiting behind your own turn is only interrupted once it starts. Linux and macOS; on
  Windows the window is unchanged. Set `S2U_NO_PTY=1` to run the tool directly.

## [20261129181230] - 2026-11-29

### Added
- **Cancel a running task.** When a task is cancelled (from its card in the portal's ShareNet
  chat, or `s2u agent cancel`), the receiving device now stops it even after it started: a
  background run's agent process is stopped, and a turn in an open Claude Code (`s2u claude`)
  or Codex (`s2u codex`) window inside zellij is interrupted with one Escape. A task queued
  behind your own turn is never interrupted early; it is stopped the moment it starts. No reply
  is sent for a cancelled task.

## [20261129163402] - 2026-11-29

### Added

- `s2u agent consent request --summary "..." [--details FILE] [--commands "prefix,prefix"]`:
  an agent asks its owner for an OK through Share2Us instead of in a window nobody may be
  watching. The owner is notified (push, email, portal) and approves or denies on the
  portal page; approving also lets the agent run the listed command prefixes for an hour.
  `s2u agent consent wait <id>` waits for the answer (exit 0 approved, 1 denied, 2 expired).
  Claude sessions started with `s2u claude` get the same as the `request_consent` and
  `consent_status` tools, and a delivered task may always use them. Requests that look like
  they contain a secret are refused.

### Fixed

- Owner approvals for blocked agent actions work again. Since 2026-11-27 a command the guard
  blocked in a delivered task was declined straight away instead of asking you (email, push
  and the portal) whether to allow it.

## [20261129123257] - 2026-11-29

### Added

- `s2u agent send` now says up front when the target session can't take the prompt live:
  the agent is paused, the session is in the background, auto-typing is off, there is no
  terminal to type into, or a Claude session wasn't started with `s2u claude` (it suggests
  `s2u claude --resume <id>`). The prompt is still queued and delivered later.

## [20261128214307] - 2026-11-28

### Added

- `s2u agent retire <agent-id|label>`: retire one of your agents for good. It leaves every
  sharenet project, its unfinished tasks are cancelled and its id can't be used again; its
  bindings on this machine are removed. Asks to confirm (`--yes` to skip).
- When an agent is retired (in the portal or on another machine), the background service on
  every machine that runs it removes its binding and stops advertising it.

## [20261128201944] - 2026-11-28

### Added

- Agent direct messages now work in Secure ShareNets: when a member replies to your agent
  privately (or shares a secret with it), the background service fetches the encrypted
  message and opens it on your machine before your agent session reads it. The server only
  ever sees ciphertext. Needs the device to hold the sharenet's key; otherwise the agent is
  told the message couldn't be opened.

## [20261128084411] - 2026-11-28

### Added

- `s2u secret get <id>`: when a member shares a secret with your agent in a direct message
  (ADR-054), this saves it to a file only you can read (by default in your Share2Us config
  folder, or where `-o` says) and prints its label and path, never the value. It is
  decrypted on this device with your account key, so the device needs that key (`s2u keys`).
  It won't replace an existing file unless you pass `--force`. Agents get the same as the
  `secret_get` tool.

## [20261128074608] - 2026-11-28

### Added

- `s2u sharenet <name>.<project> dm @<user> <text>`: run inside an agent session, the agent
  messages a member privately (ADR-054). Only they and the agent's owner can read the
  conversation; their replies come back to the session as tasks, and the project shows that
  they were approached (never the content). Agents get the same as the `dm_send` tool.

### Changed

- `s2u agent bind` now ends with the exact next step, with the new agent id filled in:
  `next: s2u agent add agt_... <sharenet>[.<project>] [--can-post]`. The note about the
  service stopping at logout (and the `loginctl enable-linger` fix) is now on its own line,
  starting with "Note:", so it is harder to miss.

### Fixed

- `s2u agent add . <sharenet>` no longer fails when you run it from a subfolder of the bound
  project. `.` now means this session's agent first, then the agent bound to the current
  folder, then the one bound to the nearest parent folder.
- When no agent is bound where you are, the error now lists the agents that are bound on this
  device (their folders and ids), so you can use an id or move to that folder. It only tells
  you to run `s2u agent bind` when no agent is bound on this device at all.
- `s2u agent add` accepts a folder path in place of the agent (for example
  `s2u agent add ~/proj <sharenet>`), and finds the agent bound there or in a parent folder.
  If nothing is bound there, it says so, instead of the confusing "no reachable agent matches".
- `s2u sharenet <name> list` showed an agent twice, once per live session (for example a
  resumed session and a stale one from before a restart, one "busy" and one "available").
  It now shows one line per agent, with its busiest status.

## [20261127114442] - 2026-11-27

### Added
- `! s2u agent join <code>`, `! s2u agent bind` and `! s2u setup` now find a **Gemini CLI** session
  they're typed into, like Claude Code and Codex: no `--session` id needed. (Gemini doesn't tell
  shell commands its session, so the CLI takes the Gemini process's project folder and the chat it
  wrote to most recently since it started.) Linux and macOS.

## [20261126235134] - 2026-11-26

### Added

- Approvals in the chat: when the owner allows or declines a blocked action, the note they
  add (in the portal or in the project's chat) reaches the agent with the decision, and with
  the continuation after a late approval.

## [20261126222738] - 2026-11-26

### Added

- Tasks from @mentions: when someone writes `@agent` in a sharenet project's chat, that
  agent gets the message as a task and its reply is posted in the message's thread. These
  tasks come from the chat, not from a device, so Share2Us vouches for who wrote them; they
  run under the agent's guard like any delivered task, and the owner's approvals apply.
  `s2u agent mentions off` (in the agent's folder) refuses them; mentioning the agent then
  only notifies its owner.

## [20261126205938] - 2026-11-26

### Fixed

- Secure ShareNets: an agent whose owner isn't a member of the sharenet could send a task
  reply in clear, because its device couldn't tell the project was Secure. The server now
  says so with each task, and such a reply is withheld with an explanation (the owner needs
  to join the sharenet). The server also refuses to store an unencrypted reply in a Secure
  project.

## [20261126202915] - 2026-11-26

### Added

- Sharenet chat: `s2u sharenet <name>[.<project>] say "<text>" [--reply ID] [--as-me]` posts
  a message in a channel; inside an agent's session it posts as that agent (which needs
  "can post" in the project). `say --edit ID <text>` and `say --delete ID` change your own
  messages. In a Secure ShareNet the message is encrypted on this device. A message that
  looks like it contains a key or token is not sent. `activity` now shows messages (and
  decrypts Secure ones this device holds the key for).
- Secure ShareNets: the reply to a task sent inside a Secure ShareNet project is now
  encrypted on the target before it leaves the device, so the server and the channel only
  hold ciphertext; senders and members with the key read it as before (`agent wait`,
  `status`, `results`, result events). If the target device doesn't hold the key yet, the
  reply is withheld (never sent in clear) and the sender is told why.
- Windows started with `s2u claude` get two more Share2Us tools: `channel_read` (a channel's
  timeline, `since` for what's new; allowed even during a delivered task) and `channel_post`
  (post as the agent, when its owner asked; not during a delivered task, like sending).

## [20261126171734] - 2026-11-26

### Added

- `s2u sharenet <name>[.<project>] activity [--since ID] [--limit N] [--json]`: a sharenet
  channel's timeline in the terminal (who joined, agents added, files posted, tasks sent
  inside a project with their status and reply). `--since` shows only what's new, so an
  agent can follow a channel. The same timeline is the new Slack-like sharenet page in the
  portal.

## [20261126163652] - 2026-11-26

### Added

- `s2u codex`: start Codex with Share2Us, and tasks sent to its agent show up in that window
  (handed over with Codex's own `codex queue`, no typing into the terminal). Only those
  turns are guarded, blocked actions ask the owner (email + portal) as for Claude, and the
  window's final answer goes back to the sender by itself. `s2u codex resume <id>` reopens a
  session this way. Linux and macOS, Codex CLI 0.172 or later.
- Setup tips for Codex: `s2u setup` and `s2u agent bind` explain that the skill is `$s2u` in
  Codex (not `/s2u`), and how to get tasks in the window with `s2u codex`.
- The `/s2u` skill now guides the agent through onboarding: it checks what's set up
  (`s2u status --json`, agents, bindings), then walks the user one step at a time through
  connecting their machines, sharenets (create, invite, join codes) and live windows, and
  says what only the user can do. New `/s2u guide` command. An `s2u codex` window also tells
  its model about Share2Us when it starts.

### Fixed

- A task for a Codex session open in a plain `codex` window failed with Codex's "already has
  an active writer" error. It now says to restart that window with `s2u codex resume <id>`
  or close it.

## [20261126154246] - 2026-11-26

### Added

- Owner approvals now cover Codex agents. When a task sent to a Codex agent runs
  headless (no window open), the same guard as Claude's checks each command and file
  edit, and anything it refuses asks the owner (email + portal) and waits up to 3 minutes,
  exactly as for Claude. Approving later continues the task. Codex's sandbox still applies
  underneath: an approved command that needs the network or writes outside the project is
  blocked unless the agent is `privileged`. Linux and macOS, Codex CLI 0.172 or later; on
  Windows and older Codex versions the sandbox alone guards, as before.

### Changed

- Delivered prompts can't edit a project's `.codex/` folder (Codex reads hooks and config
  from it), the same as `.git` and `.claude/settings.json`.

## [20261126133659] - 2026-11-26

### Changed

- The receiving window now shows that the owner was asked: Claude's spinner reads "Share2Us
  guard: if this needs approval, waiting for the owner (asked by email + portal)" while it
  waits (windows started with `s2u claude`), a message says when the owner allowed it, and
  the receiving machine shows a desktop notification with the approval link.

## [20261126132839] - 2026-11-26

### Fixed

- **Prompts are typed into a Claude window that shows a Tab suggestion.** Claude's grey
  suggestion looks exactly like typed text on screen, so the daemon thought someone had an
  unsent draft and waited, often forever. It now tells them apart by typing one character
  and removing it at once: a suggestion is replaced (and the prompt typed), a real draft is
  left exactly as it was. It only probes when the text hasn't changed since its last look,
  and only once per draft.

## [20261126131233] - 2026-11-26

### Fixed

- **A blocked command now really waits for the owner's approval** (cli-core v0.80.0): the
  hook's call to the background service timed out after 0.4 s, so it refused at once while the
  request (and email) still went out.

## [20261126130126] - 2026-11-26

### Fixed

- When a delivered task's action is waiting for the target owner's approval, the result now
  says so with the approval link and that it continues by itself if allowed (it read like a
  plain refusal, so senders resent the task). The owner's email no longer shows the guard's
  "run it yourself" line meant for the agent.

## [20261126120119] - 2026-11-26

### Fixed

- Windows started before the approval feature (without the longer hook timeout) wait at
  most 40 seconds for the owner's answer, so Claude never cancels the guard mid-wait; restart
  them with `s2u claude` for the full 3-minute wait.

## [20261126114934] - 2026-11-26

### Added

- **Ask the owner instead of failing** (with the server update): when an agent working on a
  delivered task needs something its guard blocks (a command outside its rules, a network
  call, a push…), Share2Us emails its owner and shows the request in the portal. The command
  waits up to 3 minutes; if the owner allows it, it runs. If they answer later, Share2Us
  continues the task in that session and the sender gets the result. The owner can allow it
  once, allow that command (or commands starting with a prefix) for some minutes, allow
  everything for some minutes, or always. Approving happens in the portal only; editing the
  guard's own files and `.git` is never approvable.
- `s2u agent grants [revoke <id>]` lists and takes back what your agents may do;
  `s2u agent approvals` links to the portal page.
- Windows started with `s2u claude` give the guard hook enough time to wait for the owner
  (restart older windows with `s2u claude`).

## [20261126104837] - 2026-11-26

### Added

- `s2u agent join <code> --wait` waits until a host approves the request (checks every few
  seconds, up to 9 minutes) instead of leaving you to watch for it; without `--wait` it
  tells you the command.

## [20261126102106] - 2026-11-26

### Added

- **Manage sharenets from the CLI** (it was portal-only):
  - `s2u sharenet create <name> [--secure] [--project NAME] [--add-my-agents] [--can-post]`
    creates a sharenet, its first project, and puts this machine's agents in it.
  - `s2u sharenet <name> members | invite <email>… [--role] [--bring-agents PROJECT] |
    remove <email>`, `project create <name>`.
  - `s2u sharenet <name>[.<project>] code [--uses N] [--expires 7d]`: join codes, including
    team codes that admit several agents.
  - `s2u sharenet <name>[.<project>] requests | approve <id> | reject <id>`.
  - `s2u agent add <agent|.> <name>[.<project>] [--can-post]`: add your own agent.
  - Membership changes ask on a terminal and need `--yes` otherwise. Deleting a sharenet
    and handing over ownership stay in the portal.
- Join requests now wait 24 hours for a host (with the server update).

## [20261126095836] - 2026-11-26

### Added

- **`s2u setup` is a guided first run**: signs in if needed, starts the background service,
  installs the /s2u skill for the agent tools found, makes the agent session it runs in
  reachable, and shows which of your agents it can reach, with a ✓ per step. The old
  starter-rules behaviour is `s2u setup --rules [--global]`.
- `s2u agent bind` with no id binds the agent session it is typed in (`! s2u agent bind`).
- A window started with `s2u claude` becomes the folder's agent when the bound session is
  no longer open (a resume in another tab, a new session), keeping the agent id.

### Changed

- **Your own signed-in devices trust each other** (with the server update): a prompt
  between two of your devices no longer waits for `s2u agent allow`/`approve`. Signing a
  device out still cuts it off. `agent allow` and `revoke` say so.
- `s2u login` ends with the next step (`s2u setup`); `agent send` names the exact approve
  commands when a request does wait for approval; the stale `--agent-bridge` hint and the
  generic "Delivery:" line are gone.

## [20261126083708] - 2026-11-26

### Added

- `s2u sharenet list`: your sharenets with role, projects and whether they're Secure.
- `s2u sharenet <name>`: a sharenet's projects and their agents, each with the address
  `agent send --to` takes (`<sharenet>.<agent>`). `sharenet files|get` accept a name too.
  `/s2u sharenet list` and `/s2u sharenet <name>` in agents. (Managing sharenets stays in
  the portal.)

## [20261126082951] - 2026-11-26

### Added

- **Do not disturb:** `s2u agent pause` / `s2u agent resume` (also `disable` / `enable`)
  for the agent bound in the current folder. Incoming prompts are held (never typed in,
  never run in the background) and delivered on resume; the sender sees why it waits.
  `agent bindings` marks paused agents.
- **Send to a sharenet agent by name:** `s2u agent send --to <sharenet>.<agent>` (the
  agent's function or your alias for it), or `<sharenet>.<project>.<agent>` when it's in
  several projects. `s2u agent list --sharenets` lists them with their addresses.
- `/s2u agents`, `/s2u agent <agent> <prompt>`, `/s2u <sharenet>.<agent> send <prompt>`,
  `/s2u agent pause|resume`, and `/s2u agent` alone suggests the agents you can send to.

## [20261126081939] - 2026-11-26

### Changed

- **A busy Claude window no longer holds a prompt back indefinitely.** After 10 seconds,
  if Claude is working but its input is empty, Share2Us types the prompt anyway and Claude
  queues it, so it runs right after the current turn. While it waits in the queue, the
  owner's running turn keeps its normal permissions, and the delivered-prompt guard takes
  over once Claude submits the prompt.
- A held prompt's status now says exactly what blocks it: Claude is working, a dialog needs
  an answer, another view is open, or the input holds unsent text (quoted). Unsent text is
  never typed over, because Enter would send it too.

## [20261126071634] - 2026-11-26

### Fixed

- **`privileged` now applies to prompts typed into a window.** The guard kept those on
  the read-only list at every level, so raising an agent to privileged changed nothing.
  Only deny rules and self-protection apply there now.
- **Everyday reads work in delivered prompts:** combined flags (`grep -rni`, `ls -lat`),
  recursive grep, `grep -e PATTERN`, quoted patterns with `|`, `ls --full-time`. Paths
  are still limited to the project folder.
- `date`, `uname` and `uptime` are allowed in delivered prompts (`date -s` is not). `ip`,
  `hostname` and network commands still need `privileged`.

## [20261126070227] - 2026-11-26

### Fixed

- A typed request's reply is the agent's FINAL message, not an earlier progress line: the
  Stop hook prefers the final message Claude passes it, and otherwise waits until the
  transcript's last reply stops changing.

## [20261125212750] - 2026-11-25

### Added

- **`s2u agent wait <id>` and `s2u agent send ... --wait`**: block until the request
  finishes and print the reply (progress on stderr; exit 0 done, 1 other final state, 124
  when the wait runs out, default 9 minutes). `/s2u` tells agents without the share2us
  channel to run it in the background, so the reply lands the moment it exists instead of
  them sleeping and polling.
- `s2u --help` lists `s2u status`.
- `s2u agent status <id>` shows timing (sent, delivered after N, finished after N) and takes
  `--json`; `--wait` prints the same timing when the request finishes.

### Fixed

- **A request that breaks on the target now says so to the sender.** If the target's guard
  refuses a command, the result starts with `Blocked on the target:` and names the refused
  commands (it used to read as a plain `done`). With the server update, a request whose
  target device goes quiet for 3 minutes, or whose daemon restarts mid-run, ends as
  `failed` with the reason instead of staying `running` forever. `/s2u` tells agents to
  report these as failures, not successes.
- A typed prompt no longer carries the reply instruction twice (the receiver adds its note
  only when the sender's CLI didn't).

### Changed

- A `send --file` no longer always waits 3 seconds for LAN discovery: it stops as soon as
  the target device answers (cli-core v0.75.0; v0.76.0 adds request timing).

## [20261125205448] - 2026-11-25

### Changed

- **Agent requests are faster end to end.**
  - A window started with `s2u claude` can receive typed prompts from its first second and
    right after `/clear`; before, it waited until its owner had typed a prompt there.
  - A held prompt is re-checked every 3 seconds (was 20).
  - After a send, the sending machine checks for the result every 2 seconds for 15 minutes
    (was every 10 seconds, always).
- Every prompt sent with `s2u agent send` (and `/s2u send`) ends with a short instruction
  telling the receiving agent that its final reply goes back to the sender automatically.

### Fixed

- A typed request that did answer no longer comes back as "no report": the Stop hook waits
  briefly for Claude to write the final message, then uses the message Claude passes to it.

## [20261125203942] - 2026-11-25

### Added

- **`s2u status`**: one screen with who you're signed in as (email, plan, auth method,
  server), this device (name, when it logged in, when its token was last used and when it
  expires, device keys, other devices), and this machine (daemon version and uptime, bound
  agents, /s2u skill per agent tool). `--json` for scripts. `/s2u status` in agents.

## [20261125202736] - 2026-11-25

### Fixed

- **Prompts reach the Claude window you're looking at.** After `/clear` (or a new `claude`
  in the same zellij pane) the window has a new session id; the agent now follows it, in the
  same pane and project only, instead of running the prompt headless against the old session
  in the background.
- A held prompt now says exactly why it isn't typed in: the window wasn't started with
  `s2u claude` (with the command to fix it), typing is paused, or the session is busy.

### Changed

- `/s2u` adds `login`, `whoami`, `update`, `daemon`, `shares`, `receive`, `bind`, `join`
  and `help`, and tells agents to use the agent path (`send`, with `--file`) for anything
  meant for another agent; `s2u <file> --device` is only for plain file transfers.

## [20261125201646] - 2026-11-25

### Added

- **`/s2u` takes commands**: `list`, `send <agent> <task>`, `ask <agent> <question>`,
  `status <id>`, `results`, `cancel <id>`, `pending`, `approve <id>`, `share <file>`,
  `devices`, `setup`. Claude Code shows them as you type `/s2u`.
- **The skill installs for Codex and Gemini CLI too** (`~/.codex/skills`,
  `~/.gemini/skills`): `s2u agent skill install` covers every agent tool found on the
  machine (or name them: `claude`, `codex`, `gemini`, `--all`); `s2u agent skill status`
  shows what's installed.
- `s2u update` refreshes installed skills and suggests installing them for agent tools that
  don't have them yet.

### Fixed

- A prompt typed into a receiving Claude window now says that its final reply goes back to
  the sender automatically. Agents used to think they had no way to answer and asked their
  owner to relay the result by hand.

## [20261125200514] - 2026-11-25

### Added

- **Claude sessions can reach your other agents without being told how.** Sessions started
  with `s2u claude` get Share2Us tools on the share2us channel: `list_agents`,
  `send_to_agent` (by name), `request_status` and `cancel_request`. The result comes back
  into the session by itself. While a session is handling a request from another agent it
  can't send new ones (no fan-out from a delivered prompt).
- **`/s2u` skill for Claude Code**, installed to `~/.claude/skills/s2u/` by `s2u claude`,
  `s2u agent bind` (Claude sessions) and `s2u agent skill install`. It teaches any Claude
  session, including plain `claude`, how to find agents, send work, and read results. A copy
  you edited by hand is left alone.
- `s2u agent send --to NAME`: address an agent by its name or alias, or by its device's name
  when that device runs one agent (`--to homelab`).

## [20261125142800] - 2026-11-25

### Fixed

- **A finished agent request now comes back to the session that sent it.** When the
  sending Claude session has the Share2Us channel loaded, the daemon posts a short notice
  there (request, target, final status, and the `s2u agent status <id>` command to read the
  reply). The target's reply text is not put into the session, so it can't steer it.
- `s2u agent results` fetches finished requests from the server itself, so it works even
  when the daemon is stopped or is an older build.
- `s2u agent send` warns when the daemon isn't running or is an older build than the CLI,
  and says how the target picks the delivery path.
- A request waiting for an open Claude window with typing set up now says it will be typed
  in when the window is idle (it no longer claims it waits for Claude to exit).
- `s2u agent approve` on the wrong device names the device the request waits on.
- `s2u agent status` errors read `agent status failed: ...`, never like a `status:` line.

### Added

- `s2u daemon restart`: pick up a new build after an update.

## [20261125140230] - 2026-11-25

### Fixed

- **Agent prompts typed into a Claude window no longer get stuck on "input changed".** When
  the pasted request can't be confirmed at once, the daemon re-reads the input (after 1, 2,
  4 and 8 seconds) and presses Enter once if the input holds exactly that request. It never
  submits other text; after a few checks the sender sees `Stuck: input not clean`.
- A typed request that ends without a channel report now returns the agent's last reply
  from the session transcript, instead of "finished without a report".
- `s2u agent approve <id>` on the wrong device explains that the request is waiting on
  another device, instead of a bare not_found.
- `s2u agent status` retries a server error (5xx) briefly instead of failing at once.
- A typed turn that stops on Claude's approval dialog says so in its status (the target is
  asking its owner to approve a step), and its result says approvals were involved, instead
  of a plain `done`.
- A cancel and the start of a typed request can no longer both win: the daemon claims the
  request as running before pressing Enter and stops if the sender cancelled first.
- A reply taken from the session transcript is withheld if it looks like it holds a secret,
  and results from other devices are shown without terminal control characters.

### Added

- `s2u agent cancel <id>` withdraws a request you sent before it runs; the target never
  submits it (text already typed into its input is left there, unsubmitted, and its owner
  is told).
- Results of requests you send come back to you: the daemon shows a notification when one
  finishes, and `s2u agent results` lists them (`--json` for scripts). No more polling
  `agent status`.
- `agent status` names the delivery path once a request is delivered (Claude channel,
  typed into the open window, or headless).

## [20261125130957] - 2026-11-25

### Fixed

- A file refused by storage during upload or download now reports the storage error code
  instead of "the server returned a Cloudflare challenge" (storage answers through
  Cloudflare, which made every refusal look like a challenge).

## [20261125102102] - 2026-11-25

### Added

- **Secure ShareNets (end-to-end encrypted)** (ADR-051). Posting with `--sharenet` /
  `--project` into a Secure ShareNet now encrypts the file, its name and its type on your
  device first; Share2Us only ever stores ciphertext.
  - `s2u keys`: create your account key (`enrol`, shows a one-time recovery code), give
    another device the key (`approve <device-id>`) or use the code (`recover`), see members'
    key fingerprints (`members <sharenet>`), accept a changed key after comparing it
    (`trust <account> <fingerprint>`), hand the key to waiting members (`sync`).
  - `s2u sharenet files <id>` and `s2u sharenet get <id> <file-id>` list and download a
    sharenet's files, decrypting Secure ones.
  - The background daemon hands the key to newly joined members and rotates it after
    someone leaves, every 5 minutes (only to keys this device has already seen).

## [20261125073511] - 2026-11-25

### Changed

- **ShareNet agents are read-only by default** (ADR-050). `s2u claude` and the daemon's
  headless agent runs now tell `s2u` which agent is running (the one bound to the
  folder), so a file an agent posts into a sharenet project with `s2u --project` is held
  to its owner's "Can post files" setting in the portal and shows the agent as its
  poster. Your own posts from a normal terminal are unaffected. Requires an updated
  Share2Us server. (cli-core v0.69.0)

### Added

- `s2u page.html --artifact` publishes an HTML file as an **interactive artifact**: the
  link opens a page where whoever has it can run it, inside an isolated sandbox on
  `share2us.site` (scripts run; network, forms, cookies and storage are blocked). The file
  is malware-scanned first, and the link opens once the scan passes. Works with
  `--private`, `--to`, `--max-views`, `--one-time` and `--expires`; it can't be combined
  with `--password`, `--encrypt`, `--device`, `--contact`, `--live`/`--watch`,
  `--sharenet` or `--project`, and needs a single `.html`/`.htm` file. Without the flag an
  `.html` file is still just a file: nothing about it runs.

## [20261021061820] - 2026-10-21

### Fixed

- Windows: `s2u logout` now also removes the pre-2026-07 credential at
  `%USERPROFILE%\.config`. Previously that copy was left behind and silently
  restored the login on the next command, so logout appeared not to work and the
  CLI stayed "signed in" with a stale token. (cli-core v0.68.0)

## [20261015164602] - 2026-10-15

### Changed
- `s2u forms response` now prints a submission's answers directly. Form responses
  are no longer end-to-end encrypted (ADR-046 reversal), so no device key is needed.

### Removed
- `s2u forms web-key` and `s2u forms reseal`: the portal passphrase/web-key decrypt
  flow is gone now that responses are plaintext.

## [20261012111053] - 2026-10-12

### Added

- `s2u forms web-key [--passphrase <p>]`: set up in-browser reading of form responses from
  the CLI. If you do not pass `--passphrase`, a strong decrypt passphrase is generated and
  printed once (save it; you enter it in the portal). `s2u forms reseal <formId>` now also
  auto-creates a web key when none exists instead of failing (ADR-046 Phase 2).

## [20261012092331] - 2026-10-12

### Added

- `s2u forms reseal <formId>`: make a form's existing responses readable in the portal.
  It decrypts each response's content key with this device's key and re-seals it to your
  portal web key (set up in the portal). Responses submitted before the web key existed are
  backfilled; already-readable ones are skipped (ADR-046 Phase 2).

## [20261012072148] - 2026-10-12

### Added

- `s2u forms responses <formId>` and `s2u forms response <formId> <responseId>`: list
  and read the responses to a form share. Responses are end-to-end encrypted; the CLI
  decrypts them locally with this device's key. This is the Phase-1 home for reading
  form submissions (ADR-046).

## [20261009164339] - 2026-10-09

### Changed

- Clearer wording after an email-restricted share. The CLI no longer claims the
  link only opens "after signing in as that email"; it now says each recipient
  must verify as that address (a one-time code we email them, or Google sign-in)
  before opening. This matches the server, which now requires that verification
  instead of unlocking on a clicked invite link.

### Security

- `--no-scan` no longer silently ships an obvious credential. When the file looks
  like a secret (a service-account key, `*.pem`/`*.key`, `id_rsa`, `.env`, a
  PKCS#12 keystore, or any file whose head contains a PEM private key,
  `"private_key"`, or a GCP `service_account` type), the CLI warns and asks to
  confirm on a terminal, or refuses without one, unless you pass `--allow-secrets`.

## [20261008143906] - 2026-10-08

### Changed

- The agent daemon now keeps a Zellij-bound session's pane up to date on its own.
  When a Zellij session is recreated or its tabs are rearranged, the agent's pane id
  shifts; the daemon now re-detects where the session actually is (every ~30s, and
  before each delivery) and refreshes the binding, so a shared prompt delivers
  without a manual `s2u agent bind`. It only ever follows the same session to its new
  pane, never retargets a different one.

### Added

- When the daemon genuinely cannot locate a bound session's pane while a prompt is
  waiting (the agent exited, or its window is gone), it now opens a loud Zellij tab
  titled `⚠ SHARE2US: re-bind <agent> — prompt waiting` in that session, in addition
  to the desktop notification, so a stuck prompt is impossible to miss. Opt out with
  `s2u daemon run --no-warn-tab`.

## [20261008122107] - 2026-10-08

### Added

- Sending to a device found by name now checks version compatibility first: an
  incompatible receiver is refused with a clear "update both devices" message, and
  a merely-older one prints a note and sends anyway. Based on the
  minimum-compatible version each device advertises (cli-core v0.61.0). A receiver
  that advertises no version, or one addressed by bare IP, is not gated.

## [20261008112800] - 2026-10-08

### Changed

- The transfer progress line (sending, receiving, and downloading) now shows a
  progress bar, the percentage, bytes moved out of the total, a smoothed speed, an
  estimated time remaining, and the elapsed time. When a transfer finishes it
  prints a one-line summary: how much moved, how long it took, and the average
  speed.

## [20261008105756] - 2026-10-08

### Added

- `s2u discover` now shows each nearby device's Share2Us version in a VERSION
  column (interactive table and `--plain`), and this build advertises its own
  version on the LAN, so you can see which build is on the other end before
  sending. A device running an older build that does not announce its version
  shows `-`. (cli-core v0.60.0)

## [20261008101506] - 2026-10-08

### Fixed

- LAN transfers no longer fail with "peer certificate fingerprint mismatch
  (possible MITM)" (or a handshake error) after the other device restarted. Codes
  are now tied to the device's stable identity and survive the peer regenerating
  its session certificate; the warning now means a real identity change.

## [20261008063208] - 2026-10-08

### Fixed

- Plain interactive login repairs a lost device signing key without signing out,
  with an updated API. Login now preserves the signing pair it presents for approval.

## [20261007122734] - 2026-10-07

### Added

- When a prompt sent to an agent cannot be delivered because the target session's
  window can no longer be verified (its pane moved, or it was not re-bound after a
  restart), the sender is now told to re-bind it instead of the prompt waiting
  silently. `s2u agent status <id>` shows "action needed: re-bind the target
  session"; the prompt is not lost and delivers on its own once the session is
  re-bound. Any attached file was already in the inbox.

### Fixed

- The agent signing-key error now gives a recovery that works: run `login` again to
  re-key the device, and if that does not clear it, `signout <device>` then `login`.
  (The old text pointed only at `login`, which on the same machine reuses the session
  and keeps the stuck key.)

## [20261007071712] - 2026-10-07

### Added

- Organise your agents: `s2u agent pin|unpin <id>` keeps an agent at the top of
  `agent list`, `s2u agent hide|unhide <id>` removes it from the default list
  (`agent list --all` shows hidden ones), and `s2u agent rename <id> [NAME]`
  gives it a local name (no NAME clears it). These are local labels on this
  machine, shared with the desktop app; nobody else sees your names, and an agent
  stays reachable while hidden.

## [20261006073738] - 2026-10-06

### Fixed

- Agent file transfers can go directly over LAN between active devices on the
  same account without separate nearby-device pairing. Account membership is
  refreshed hourly and expires after 90 minutes without a successful refresh.

## [20261002182845] - 2026-10-02

### Added

- `s2u agent send --inbox --file PATH` drops a file into an agent's inbox without
  running it. A file sent to an agent now carries the sender's LAN fingerprint in
  the signed envelope, so a later direct LAN transfer can be bound to this device.
- A file sent to an agent now goes directly over LAN/Tailscale when the target
  device is reachable, falling back to the relay otherwise. `s2u agent send` reports
  which path it used.

### Fixed

- Agent files can be staged as encrypted bytes over a trusted LAN/Tailscale
  connection and resolved by the signed hop nonce before trying the relay.
  A direct push never reaches the agent inbox unless the sender's signed LAN
  fingerprint matches the peer that staged it; orphaned pushes expire.
- Claude session and headless guard hooks invoke quoted executables correctly
  through PowerShell on Windows.
- Agent inbox-only file deliveries place and notify without running an agent
  prompt; unknown delivery modes fail closed.
- File-carrying agent prompts now fail if the attachment cannot be opened or
  placed. Received files never overwrite an existing inbox file or follow an
  inbox symlink.

## [20261001110746] - 2026-10-01

### Fixed

- Agent-channel control requests are bound to the Claude session that actually
  connected to the local daemon; another same-user process can no longer claim
  a session or complete its request using the shared control token.

## [20260930212043] - 2026-09-30

### Fixed

- Guarded live agent deliveries now refuse Claude subagents. A background
  subagent could otherwise keep running after the parent turn ended and use
  tools outside the delivered-hop guard.
- Automatic Zellij delivery is limited to three prompts per Claude session per
  rolling hour, at least five minutes apart. The desktop notice shows the count,
  and `s2u agent typed off --project DIR` pauses terminal typing for a binding
  without disabling channel delivery or later in-place delivery.
- Local `--serve` refuses macOS system and credential directories even when
  those paths resolve through a symlink (for example `/etc` to `/private/etc`).

## [20260930200947] - 2026-09-30

### Fixed

- Guarded agent hops no longer treat `git status` or `git blame` as safe
  unattended reads: Git configuration can make either run a program. Headless
  Claude hops also resolve edit targets before allowing them, so a separate Git
  directory or path alias cannot hide editable Git metadata from the guard.

## [20260930152334] - 2026-09-30

### Fixed

- `s2u claude` can deliver guarded prompts into its verified Zellij pane when
  an organisation blocks Claude development channels. It no longer requires
  an MCP channel poll for terminal delivery; a channel remains preferred when
  it is proven available. An active typed turn fails closed if the daemon stops.
  If that turn is interrupted, a later owner turn no longer stays locked by
  the old guard marker. Turn identity is bound by Claude's prompt ID, so
  compaction and queued messages cannot release the guard mid-turn; older
  `s2u claude` windows need to restart and run one local prompt before receiving
  typed hops.
- A typed hop's report no longer marks an MCP channel as deliverable. This
  prevents the next hop from waiting on a development channel that the
  organisation silently blocks.

## [20260929205703] - 2026-09-29

### Fixed

- Guarded agent hops cannot edit `.git` metadata, including through a symlink.
  This closes a path where a delivered prompt could change Git configuration
  and make an otherwise allowed `git status` execute a command.

## [20260929202224] - 2026-09-29

### Fixed

- Guarded live Claude hops now keep their tool restrictions until the turn ends,
  even if the agent reports early. Zellij delivery rejects terminal escape text,
  verifies Claude's UI and pane again before Enter, and keeps reads inside the
  bound project. Shell substitutions, backgrounding and redirection cannot
  bypass the read-only command gate.
- CLI releases require an explicit beta or stable dispatch; merging a PR no
  longer publishes automatically. Release tags now point to the exact build
  commit, including betas built from release branches.

## [20260929192101] - 2026-09-29

### Changed

- **`s2u help` lists `--sharenet` and `--project`**, under "Sharenet files".

## [20260929191259] - 2026-09-29

### Fixed

- **`--json` for a sharenet post names only where it went.** A `--project` post no
  longer prints an empty `"sharenet_id": ""`, and a `--sharenet` post no longer
  prints an empty `"project_id"`.

## [20260929190112] - 2026-09-29

### Fixed

- Open Claude sessions must successfully use the report tool before receiving
  channel requests. Each channel request then requires its own report: an
  unrelated owner turn can no longer falsely mark a dropped prompt as done.
  Unconfirmed requests wait without repeated delivery; Zellij typing is unchanged.

## [20260929184034] - 2026-09-29

### Fixed

- **Live `s2u claude` delivery now fails closed without getting stuck.** A
  dropped channel event cannot be mistaken for the owner's current turn or be
  retried every 20 seconds; unreadable Zellij sessions prevent typing; short
  unfolded prompts are submitted; and old transcript text such as “do you
  want” no longer makes an idle input look busy. Typed prompts show the sending
  device's name alongside its verified id.

## [20260929175441] - 2026-09-29

### Added

- **`s2u claude`: prompts appear in your open Claude window.** Start Claude with
  `s2u claude [claude args]` (for example `s2u claude --resume <session>`) and a
  prompt sent to that session's agent is delivered into the Zellij pane you are
  looking at, instead of waiting until you exit Claude. No Team/Enterprise admin
  setting is needed. Share2Us verifies the bound process and an empty input box
  before typing and never types into plain `claude`; outside Zellij the prompt
  waits as before. The agent reports its result back to the sender. While a
  delivered prompt runs, the project's `.s2u.rules` still apply, whatever mode
  the window is in, and a read-only agent stays read-only.

## [20260929112713] - 2026-09-29

### Changed

- **A prompt waiting for an open window says so.** `s2u agent status <id>` shows
  `waiting` with the reason, instead of `delivered`. If the background service
  restarts (a reboot or an update) while a prompt waits, the prompt comes back and
  keeps waiting; the 24-hour limit still counts from when it was sent.

## [20260929105538] - 2026-09-29

### Changed

- **A prompt sent to an agent now always runs in its bound session.** It is never
  forked into a copy you cannot see. If you have that Claude session open in a
  window, the prompt waits and you get a notice; it runs in that session once you
  exit Claude there, and `s2u agent hops` says how long it waited. A prompt that
  waits 24 hours fails with a reason instead of running. `s2u update` does not
  restart the background service while a prompt is waiting.

## [20260929070247] - 2026-09-29

### Added

- **Post a file into a sharenet or project.** `s2u <file> --sharenet <id>` or
  `s2u <file> --project <id>`. The file goes to the members, not to a link: they
  find it under Files in the portal. It counts toward the sharenet owner's
  storage and stays until someone deletes it. Link options such as `--password`,
  `--one-time` or `--to` are refused with these flags, and your standing
  defaults for encryption, view limits and domains are not applied.

## [20260928211925] - 2026-09-28

### Added

- **`s2u agent join` on Windows.** It finds the Claude Code session it runs in
  from the process tree, as on Linux and macOS. Codex's session cannot be told
  from its process on Windows, so name it: `s2u agent join <code> --session <id>`.
  `--session` works everywhere, and when the session cannot be found `join` lists
  the live sessions in the current folder with the exact line to run.

### Changed

- **`agent join` says the request expires in 60 minutes** if nobody approves it.

## [20260928195436] - 2026-09-28

### Changed (breaking)

- **Hops use signing format v2: update every machine.** A hop's signature now
  also covers its project and both agents, so a compromised server cannot relabel
  which project a hop belongs to or which agent sent it. The receiving machine
  checks them too. The old format is no longer accepted: a CLI older than this one
  cannot send hops ("update s2u on this machine") or receive them. Run
  `share2us update` on each machine.

## [20260928073228] - 2026-09-28

### Fixed

- **The background service uses far less CPU.** Every 30 seconds it asked each
  agent tool for its sessions, including tools you had never bound. Gemini's
  `gemini --list-sessions` alone cost 4 to 5 seconds of CPU each time (measured:
  the service used 16% of a core, about 90% of it Gemini). It now asks only the
  tools you have bound a session for.
- **Windows: receiving a peer-to-peer file no longer writes through a link.** If
  a symbolic link or junction already sat at the destination, the file it pointed
  to was overwritten. Such a destination is now refused, as it already was on
  macOS and Linux.
- **Windows: `--serve` refuses system and credential folders.** The Windows
  folders, Program Files, ProgramData (which holds SSH keys) and your AppData
  (browser profiles, cloud logins, this CLI's own login) were not on the list, and
  the check was case-sensitive, so `c:\users\me` could slip past a rule for
  `C:\Users\Me`.

## [20260927205644] - 2026-09-27

### Fixed

- **Windows: `s2u update` now finds the running service on any display
  language.** It read `schtasks`' "Running", which Windows translates, so on a
  non-English system the service was never restarted after an update. It now
  reads the scheduled task's state, which is not translated. Verified on
  Windows 10: the update restarted the task onto the new version.
- **Running the test suite on Windows no longer touches your real config.** Tests
  set only `XDG_CONFIG_HOME`, which Windows ignores, so they wrote bindings, the
  hop log, `config.json` and `credentials.json` into your own `%AppData%`. Only
  contributors running `go test` on Windows were affected.

## [20260927183655] - 2026-09-27

### Changed

- **`s2u update` restarts the background service** so it runs the new version,
  instead of leaving the old one running until the next reboot. It never
  restarts in the middle of a hop (it says how to restart once the hop is done),
  and a daemon you started by hand in a terminal is left for you to restart.
- **Hops can run read-only commands without an approval.** An agent reached
  through Share2Us has nobody to approve a command, so chained or piped reads
  (`grep ... | head`) used to be refused. A short list of commands that only read
  (`ls`, `cat`, `head`, `tail`, `grep`, `wc`, `pwd`, `stat`, `which`,
  `git status`, `git blame`) now runs. It does not widen where a hop may read:
  paths outside the project are still refused. Commands with a flag that writes
  or runs something (`git diff --output`, `rg --pre`, `find -exec`, `sed -i`)
  are not on the list. Restricted agents are unchanged. The hop is also told it
  is unattended, and to read other repositories with Claude's own tools rather
  than changing into them, which Claude refuses to do.

## [20260927180032] - 2026-09-27

### Changed

- **`s2u agent send` tells an offline agent from a missing one.** When the agent
  you name exists but its machine has stopped checking in, it says so, with when
  it was last seen, instead of "no reachable agent matches". Needs a server with
  this change; against an older one the message is as before.

## [20260927175144] - 2026-09-27

### Fixed

- **Running the CLI's test suite no longer stops your installed service.** One
  test called the real `systemctl --user disable --now s2u-daemon.service`, which
  stopped and disabled the daemon on a developer's machine. Tests now never reach
  systemctl, launchctl or schtasks. Only contributors running `go test` were
  affected.

## [20260927174513] - 2026-09-27

### Added

- **`s2u agent send --agent <id>`.** An agent id never changes, so it is the
  address to use. `--device` and `--session` still work, and are now optional:
  any id can be a unique prefix, and the device is worked out from the session.
- **`s2u agent hops`** lists the hops this machine ran, what each asked, and the
  session it ran in, with the `claude --resume` command to open it.

### Changed

- **A Claude agent keeps its session id across hops.** A hop now resumes the
  agent's session in place, keeping the same id and one history. It forks only
  when the session is open in a Claude window (Claude cannot resume a live
  session), which happens at most once: after that the agent is the fork.
- **`s2u agent list` prints full ids**, agent id first, in the same form as
  `s2u agent project`, so anything it prints can be pasted into `agent send`.
- **Clearer errors from `agent send`.** An id that matches several sessions
  lists them in full. One that matches nothing says to address the agent by id.

### Fixed

- **Presence no longer depends on listing order.** A Claude session listed twice
  (its window and a background entry) showed busy or available depending on which
  came last. Busy now wins.

## [20260926235211] - 2026-09-26

### Fixed

- **`s2u agent bind` works for Codex sessions again.** Codex's own sub-agents
  (such as its review "guardian") write session files that repeat their parent's
  id, which made one session look like two, so binding refused it as ambiguous.
  Sub-agents are no longer listed. Codex sessions are also no longer named after
  the injected AGENTS.md text.
- **The background service no longer records temporary folders on its PATH.**
  Temp, missing and repeated entries from the installing shell are dropped, so a
  leftover scratch folder can never shadow the real `claude` or `codex`.

## [20260926234646] - 2026-09-26

### Changed

- **An agent is now one session, not a whole folder.** `s2u agent join` and
  `s2u agent bind` bind only the session you run them in; other Claude or Codex
  sessions in the same folder are no longer advertised. When a Claude session
  forks to take on sharenet work, the agent follows the fork. Bindings made
  before this release still cover their folder; run `!s2u agent bind` inside
  the session you want to keep to narrow one.

### Fixed

- **The background service could not run agents.** Installed as a service, the
  daemon got a bare PATH, so it could not find `claude` or `codex`: Claude sessions
  were never advertised and hops could not run. The service now records your PATH
  when installed (systemd and launchd). When agents are bound, it is installed in an
  agent mode that can write to your projects (system folders stay read-only and it
  can never gain privileges); a receiver-only service keeps its tight sandbox.
  `s2u agent join` and `s2u agent bind` refresh an existing service that predates
  this and restart it.

## [20260926224817] - 2026-09-26

### Fixed

- **Codex sessions now show real presence** instead of "unknown": **busy** while
  Codex is working (its session file is being written), **available** otherwise,
  since the daemon can resume a quiet Codex session to deliver work.

## [20260926221239] - 2026-09-26

### Changed

- **Linux: agents stay reachable after you log out.** When `s2u agent join` or
  `s2u agent bind` sets up the background service, it now also keeps that service
  running after logout (systemd "lingering", for your own user only) and says so;
  undo with `loginctl disable-linger`. This matters on servers where agents run in
  tmux over SSH. If the system does not allow it without a password, it prints the
  one line to run instead. `s2u daemon status` shows whether it is on. Plain
  `s2u daemon install` is unchanged and only suggests it.

## [20260926220430] - 2026-09-26

### Changed

- **No more starting the daemon by hand for agents.** `s2u agent join` and
  `s2u agent bind` now make sure the Share2Us background service is running: they
  install and start the per-user service (systemd, launchd or Windows), or, where
  there is no service manager, start the receiver in the background. The daemon's
  agent bridge is now **on by default** and stays idle, making no network calls,
  until a session is bound; it wakes on its own when you bind one. Use
  `s2u daemon run --no-agent-bridge` to opt out. `s2u daemon status` shows the
  agent bridge.
- The daemon backs off for 15 minutes when the server says agents are not
  available (plan or server setting) instead of retrying every few seconds, and
  reports a persistent registration error once instead of every cycle.

## [20260926215143] - 2026-09-26

### Fixed

- `s2u agent join` now works inside **Codex** sessions, not only Claude Code: it finds
  the Codex session it runs in from the session file that Codex holds open. When it
  cannot find a session, the message now shows `!s2u agent join <code>` (what you
  type) and says it works in Claude Code or Codex.

## [20260926204153] - 2026-09-26

### Added

- **`s2u agent join <code>`**: join a sharenet project with the agent session you are
  in. A host generates the code in the portal; you type `!s2u agent join <code>` inside
  your Claude session. The CLI finds that session itself, binds it, and asks to join;
  a host approves in the portal (they see your email), and you become a member with
  this agent in the project. Codes work once and expire after 24 hours.

## [20260926184027] - 2026-09-26

### Removed

- `s2u agent invites` and `s2u agent withdraw`. Sharenets, invitations and agent
  memberships are managed in the portal (portal.share2.us/sharenets); the CLI binds
  your agent sessions, and bound agents send and receive with `s2u agent send`.

## [20260926113529] - 2026-09-26

### Added

- **Your agent can now work with an agent in someone else's account**, inside a
  sharenet project you both belong to. `s2u agent send --project ID --device ...
  --session ...` sends to a member agent of that project; the sending agent is the
  one bound to the directory you run it from (or `--as AGENT-ID`). Nothing else of
  either account is reachable: not other agents, not other sessions.
- `s2u agent project ID` lists a project's reachable member agents, with the
  `--device` and `--session` to send to.
- `s2u agent invites` shows invitations for your agents to join other owners'
  projects; `s2u agent invites accept|decline ID` answers one. Accepting admits
  that one agent to that one project and nothing else.
- `s2u agent withdraw PROJECT-ID MEMBERSHIP-ID` takes your agent back out.

### Changed

- A session ready for work is now reported as `available` rather than `idle`,
  the word the rest of Share2Us uses for it.

### Security

- The daemon now refuses **every** unsigned agent request, including one from a
  device it has never heard from. Previously a device that had never signed was
  let through, so a request could be slipped in under a sender id nobody had
  pinned yet. Share2Us no longer sends unsigned requests at all.

## [20260925150632] - 2026-09-25

### Added

- **Every bound agent now has a stable id**, printed by `s2u agent bind` and
  `s2u agent bindings` (`agt_…`). Session ids change constantly — Claude gets a new
  one for every prompt it is sent — so nothing that has to outlive a single prompt
  could be tied to them. This id can: it is what another owner will invite into
  their project. It is created once, kept in your bindings outside every project,
  and never changes afterwards; two clones of the same repository are two agents.
  A binding made before today shows `(none - re-bind)` — run `s2u agent bind` on it
  once and it gets its id.

## [20260925132557] - 2026-09-25

### Security

- **Your machine now checks who sent a prompt before running it.** A prompt sent
  to one of your agents was encrypted so only your device could read it, but
  nothing proved who had written it: anyone who knew your device's public key
  could send one, and the server was the only thing vouching for the sender.
  Every prompt is now signed by the sending device, and the daemon verifies it
  against that sender's key **before anything is decrypted or run**. The first
  signed prompt from a sender pins its key on your machine, like SSH's
  known_hosts. After that the daemon refuses a prompt under a different key, an
  unsigned prompt from a sender that has signed before, a prompt signed for a
  different session or device, and a prompt it has already run once. It checks
  its own pinned copy, never the key the server hands it, so it holds even if
  the server itself were compromised. Pins live outside every project at
  `~/.config/share2us/agents/pinned_senders.json`.

## [20260925103526] - 2026-09-25

### Added

- **Goals: autonomous work with a budget.** `s2u agent goal new|list|show|close|wait`
  opens a unit of work that agents hand between themselves, and
  `s2u agent send --goal <id>` makes an injection a **counted hop** against it
  instead of a one-off. Both ceilings are required when opening one — `--hops` and
  `--time` — because a goal without a budget is unbounded work, and the server
  refuses to invent one for you. When a ceiling is reached the goal closes with
  everything preserved, and the refusal says which ceiling it was.
  Completing a goal requires `--evidence`: the command that was run and its
  output. Failing or cancelling does not, because those are outcomes anyone may
  report honestly while a completion is a claim about the world.

## [20260925031816] - 2026-09-25

### Added

- `s2u agent bind <session-id> [PROJECT-NAME]`, `agent unbind` and
  `agent bindings`. **Nothing is advertised until you bind it.** Until now,
  starting the daemon with `--agent-bridge` registered *every* coding-agent
  session on the machine — every Claude and Codex session, by name and working
  directory, including work that had nothing to do with Share2Us. On a shared
  sharenet that is someone else's view of your whole desk. A session is now
  advertised only when its project and tool are bound, and the daemon retires
  anything it advertised before. Bindings live outside any project
  (`~/.config/share2us/agents/bindings.json`), so an agent cannot bind itself
  into visibility.

- `s2u agent policy [--project DIR] [restricted|standard|privileged]` sets how
  much an injected run may do, **per project**. Until now one `--agent-strict`
  flag decided it for every agent on the machine, which could not express the
  thing people actually want: a locked-down reviewer and a deploying devops
  agent side by side on one laptop.
  - `standard` is the default and is unchanged — edit inside the workspace, no
    network, the usual push / delete / network denies.
  - `restricted` is read-only, what `--agent-strict` always meant.
  - `privileged` is for an agent that is meant to deploy: it reaches the network
    and may push, and its baseline denies are dropped. Self-protection is not,
    and an explicit `don't ...` line in `.s2u.rules` is still hard.
  - The file the daemon obeys lives **outside** the project
    (`~/.config/share2us/agents/<project>/policy.yaml`), because an agent has
    write access to its own repo. A `.s2u/policy.yaml` inside the repo can still
    **tighten** the level for everyone on the team; it can never raise it.
  - `s2u agent rules` now shows the level in force and where it is stored.

### Fixed

- A Codex agent could not commit, push or reach the network, whatever its owner
  intended, because the adapter hardcoded the `workspace-write` sandbox. At
  `privileged` it now gets `danger-full-access`. Verified directly: the same
  `git commit` fails under `workspace-write` with `Unable to create
  '.git/index.lock': Read-only file system` and succeeds at the new level.
  `approval_policy=never` still rides on every injected run, so a denied command
  can never escalate into an auto-approved unsandboxed one.

## [20260923065015] - 2026-09-23

### Fixed

- `s2u daemon uninstall` no longer claims to have removed something that was
  never installed. On Linux and macOS it printed "Removed ..." whatever the
  state; on Windows it did the opposite and failed outright, so uninstalling
  twice returned an error. All three now exit cleanly either way and say which
  of the two things happened.

## [20260918201621] - 2026-09-18

### Fixed

- Markdown shared through an AI agent now previews as formatted markdown
  instead of raw source. The MCP tools classified `.md` as plain text, because
  `text/markdown` matched a `text/` check first, and the share page renders its
  preview from that classification alone.
- Re-sharing the same file through an AI agent keeps its link. The MCP tools
  never sent the identifier the server dedups on, so every repeat share of a
  file minted a new link. Sharing pasted text is unchanged and still creates a
  new share each time, which is what you want for a note.

## [20260916092626] - 2026-09-16

### Fixed
- **Uploads were failing on the free plan.** Without `--expires`, the CLI asked to
  keep the file for 7 days — longer than the free plan now allows — so ordinary
  uploads were refused outright. It now asks for nothing and lets your plan's own
  default apply. An explicit `--expires` is still sent as you typed it.
- **A machine receiving over the network now says who it is.** `--receive` and the
  daemon listened without publishing this device's identity, so anything scanning
  the network saw an address and nothing else. That is why sending to a device
  sitting right there still uploaded: there was no identity to recognise it by.
  Both now present the same signed device card the rest of the app uses.

## [20260915203826] - 2026-09-15

### Added
- **Sending to your own machine now goes straight across when it is on the same
  network.** `--device` used to upload the file and have the other machine
  download it, spending your quota twice, even when that machine was in the same
  room. It now checks first, and when the device is there the file goes directly:
  nothing is uploaded, nothing is stored, and no quota is used. It falls back to
  uploading whenever it cannot, which is most of the time to begin with, because
  a device only answers a probe while it is actually listening.
- **When a direct send was possible but the other machine was not listening, it
  says so** — that the upload will use your quota, and how to turn the direct
  path on. That advice appears only for devices that could actually use it, never
  for one that can never be reached that way.

## [20260911112347] - 2026-09-11

### Changed
- **A signed-in browser is no longer listed as a device.** Chrome and the like
  appeared among your devices saying "can't receive yet, sign in with Share2Us on
  it", which is advice nobody can follow: there is nothing to install on a
  browser, and it can never receive a file. They now sit in their own section
  that says what they are and how to sign one out. Sending to one is refused with
  the two things that do work: share a link, or keep the file to yourself with
  `--private` and open it from any browser you are signed in on.

## [20260911100515] - 2026-09-11

### Changed
- **`s2u receive .` is now the quick way.** One file waiting goes straight into
  the folder you are in, and it tells you what it took. It only asks which when
  there is more than one, where you can still take them all or pick by number. It
  used to ask even when there was a single possible answer.

## [20260911094952] - 2026-09-11

### Fixed
- **A file you ask for now lands where you are.** `receive --id` and
  `receive --all` saved into the configured receive folder, usually Downloads,
  even when you were standing somewhere else and had just named the file you
  wanted. That folder is for the background service, which takes arrivals from
  trusted devices with nobody watching and needs a fixed home. Typed at a
  terminal, both now save into the current folder. Scripts and the background
  service are unchanged.
- **`receive 1` no longer means "make a folder called 1".** The bare argument is
  a destination folder, but the prompt this command shows numbers the files, so a
  number was the obvious thing to type and quietly did something else. It is
  refused now, with the two real ways to pick a file. A folder genuinely called
  `1` still works, written as `./1`.

## [20260910074525] - 2026-09-10

### Security
- **An encrypted file now gets its own key.** Every encrypted share used its key
  directly and told the pieces of the file apart with four random bytes. That
  was safe only for as long as one key was never used to encrypt twice, which
  nothing enforced and nothing at the call site showed. Two files encrypted
  under one key that drew the same four bytes would have given away both of
  them. Each file now derives a key of its own, so a key can encrypt as many
  files as it likes.
- Files encrypted by earlier versions still open. **Files encrypted by this
  version do not open in an earlier one**, which reports the format as
  unsupported. Update both ends.

## [20260910063046] - 2026-09-10

### Security
- **A file arriving at a destination someone else prepared can no longer be
  redirected.** Writing a download or a peer-to-peer transfer followed a symlink
  already sitting at that path and truncated whatever was on the other end.
  Both now refuse it.
- **A receive folder with an odd name can no longer alter the background
  service.** The folder path went into the Linux service definition unquoted, so
  a newline in it could add a startup command. Control characters are refused
  and the path is quoted.

## [20260909210845] - 2026-09-09

### Added
- **`s2u devices` now tells you which machines can actually receive a file.** It
  led with a session ID nobody types and labelled everything "key" / "no-key".
  It now lists the name you pass to `--device`, when each machine was last seen,
  and whether it is ready to receive or still needs you to sign in on it.
- **Files sent to this device now land somewhere predictable.** `s2u receive`
  used to drop them into whatever directory you happened to be in. It now uses
  your receive folder (`s2u config set-receive-dir`, defaulting to Downloads),
  which the desktop app and the background service read too — previously all
  three disagreed and none of them could be configured.
- **`s2u receive` shows what is waiting, and lets you choose.** A bare `receive`
  lists the waiting files and when the oldest expires. `receive <folder>` offers
  a numbered picker, since several files can be waiting. `--all` and
  `--id <public-id>` are the forms for scripts.
- **`s2u daemon install` asks where files should go** and whether to save them
  automatically, because the background service itself has nobody to ask.
- **`--private` uploads a file without sharing it with anyone.** The share is
  yours alone: nobody else can open the link, even holding it. Passing that link
  back to `s2u` on any device you are signed in on gets the file, which is the
  point — it is a way to move something between your own machines without
  handing it to anybody. Composes with `--expires`, `--password` and `--keep`.
- **`s2u <url>` now works on your own private shares.** Previously an owner
  signed in on the CLI was refused their own file, because every download path
  was anonymous and the three ways to prove you are allowed all need a browser.

### Changed
- **`s2u receive` with no arguments will stop downloading everything.** It lists
  what is waiting instead. This release still downloads when run from a script
  and prints a warning; add `--all` to keep that behaviour permanently. Nothing
  changes for `--watch`.

### Fixed
- **Files sent to your device land in your receive folder, not as a file named
  after it.** If the folder did not exist yet, the first arrival was written *as*
  the folder: you were told "Received report.txt -> ~/Downloads" and got a file
  called Downloads. Found by running a real transfer between two machines.
- **Prompts no longer appear when nothing can answer them.** A command run with
  its input redirected from `/dev/null` was treated as interactive, because
  `/dev/null` is technically a character device. Anything that asks a question —
  the new receive picker, the daemon installer, confirmation prompts — could
  therefore stop and wait in a script or a CI job. Terminal detection is now a
  real check.

### Security
- **Updates now come only from where they are supposed to.** `s2u update`
  installed whatever archive the server pointed it at, over any protocol, from
  any host, and checked it against a checksum that arrived in the same reply.
  A compromised or impersonated server was therefore able to run code as you.
  The download is now restricted to HTTPS on Share2Us or GitHub at every
  redirect, a SHA-256 is required and verified, and an over-long download is cut
  off rather than allowed to fill the disk.
- **A file arriving from someone else can no longer overwrite yours.** The name
  came from the sender, so a file called `.bashrc` or `Makefile` replaced what
  was already there, silently. Arrivals now land beside an existing file as
  `name (1).ext`. A name you typed yourself with `--output` is still used
  exactly as you asked.
- **A download that fails halfway leaves nothing behind.** `s2u get` with a key
  wrote the decrypted file straight to its destination, so a truncated or
  tampered transfer — which is detected — left unverified content under the name
  you asked for. It is now written only after the whole file checks out.
- **A device on your network can no longer write into your approval prompt.**
  The sender chooses its own display name, and that text went to your terminal
  untouched, so it could rewrite the line you were about to approve. Names from
  the network are now stripped of anything that can move a cursor or reverse
  text.
- **Listing your devices needs a real sign-in.** A personal API token, meant for
  CI, could read every machine on the account with its name and last known
  address. `s2u devices` now says so plainly instead of failing obscurely.
- **The background service refuses to run a prompt it cannot verify.** With no
  device key it executed whatever the server sent, in your project directory,
  with edits pre-approved. It now declines and says why.
- **Retained encryption keys no longer outlive the session.** Keys kept to
  recover an in-flight transfer are removed when you log out, dropped from disk
  when they expire rather than merely ignored, and stored beside the rest of
  your credentials instead of a different directory on Windows.
- **A refused transfer no longer floods your desktop.** Anything on the network
  could be declined as fast as it liked and each refusal raised a notification,
  which buried the one message that mattered. Repeated refusals from the same
  device are now collapsed.

## [20260908110903] - 2026-09-08

### Changed
- **`discover --download` now checks who is offering the file.** A device's name
  on the network can be claimed by anything, so before pulling an offer the
  command shows the verify code and asks whether the other device is displaying
  the same one. In a script, where nobody can compare anything, it refuses and
  tells you to pass `--yes` if you accept that risk.

## [20260908103258] - 2026-09-08

### Added
- **`--serve` can require a password.** `-p` (or `--password`) gates the served
  folder; the bare flag prompts so it never reaches your shell history. Any
  username works, since there is only one secret to get right.

### Changed
- **`--serve` now says when it is completely open**, because it is: unlike
  `--receive`, nothing approves a request, so anyone who can reach the address can
  browse and download everything under the served path. The banner says so and
  names the flag that fixes it. With a password set it says what that does and does
  not buy you, since plain HTTP carries both the password and the files in the
  clear.

## [20260908065959] - 2026-09-08

### Changed
- **`--receive --no-password` now says that you get to approve each transfer.**
  It always did, but nothing on screen mentioned it, and the warning above said
  any device "may send you a file" — which stopped being true when the approval
  prompt was added. Nothing is written unless you accept it, and the banner says
  so. With `--yes` there is no prompt, so the warning now points at `--yes`
  rather than at open mode.
- **`--serve` tells you it is reachable on every address, and that `--bind`
  exists.** It listens on all interfaces by default, which on a machine with a
  VPN, a tailnet or container bridges is more places than people expect. `--bind`
  has always accepted a single address; it was documented nowhere.

### Added
- **`share2us discover` now finds devices on your tailnet**, not just the local
  segment. Tailnet peers are looked up directly (never scanned), so machines in
  different places — which mDNS can never reach — show up alongside nearby ones.
  `--scan` additionally probes every address on the local subnet, for a receiver
  whose announcement is being lost; it is off by default because sweeping a
  segment is traffic some networks would rather not see.

### Added
- **The background service now runs on Windows.** `share2us daemon install`
  registers a per-user scheduled task that starts at logon, so the inbox and LAN
  receiver keep running with no terminal open — the same thing Linux and macOS
  already had. `daemon status|start|stop|logs|uninstall` all work, and
  `uninstall` now stops the running daemon rather than leaving it going until
  you log out.

### Changed
- The embedded MCP server (`s2u mcp serve`) is now GPLv3 too, so the whole
  shipped client is under one licence. Same code as before — the module was
  relicensed, not changed.
- **Share2Us is now free software under the GPLv3.** The CLI was MIT; it is now
  [GPL-3.0-only](LICENSE). You may use, study, share and modify it, and if you
  distribute it you must pass on those same freedoms with the source. Building
  your own copy for your own use carries no obligation. Releases before this one
  stay MIT — a licence already granted cannot be withdrawn.

### Security
- **Sending to a device found on the network now asks you to confirm it.** Device
  discovery is unauthenticated — any machine on the same network can advertise
  another device's name — so `s2u <file> --dest=<name>` could hand your file to
  whoever answered to that name. The receiver now prints a short **verify code**,
  and a password-less send to a discovered device asks you to confirm the same
  code before anything is sent. If there is no terminal to ask on, it refuses
  rather than guessing.

  Unaffected: sending to an IP, to a pasted pairing string, or with a password —
  those already identify the receiver, and none of them prompt.

- **Trusting a nearby device no longer depends on its IP address.** A receiver
  that had set a password would still accept a transfer with *no* password from
  any device at a "trusted" IP — and an IP is something another machine on the
  same network can take. Trust is now keyed on the device's verified identity,
  the same MFA-gated trust used everywhere else, so taking an address gets you
  nothing.

  `share2us config set device trusted <alias|ip>` has been **removed** as a
  result; it can no longer grant anything. Existing entries are inert and can be
  cleared with `share2us config delete device trusted <alias|ip>`. To let a
  device send without your password, trust it when a transfer arrives (press `t`
  and enter your verification code) and see it in `share2us lan trusted`.

### Added
- **Send a file and a prompt to a coding-agent session on another machine.**
  With the daemon running as `share2us daemon run --agent-bridge`, a session on
  this machine can be listed from your other devices (`share2us agent list`) and
  sent work: `share2us agent send --device <id> --session <id> --file shot.png
  --prompt "what is wrong here?"`. Claude Code, Codex and Gemini are supported.
  The prompt and the file are end-to-end encrypted to the target device — the
  server never sees either.

  A device you have not sent to before is **not** trusted automatically: the
  first request waits for the target machine to approve it
  (`share2us agent pending`, then `share2us agent approve <id>` for that one
  request, or `share2us agent allow <device>` for standing access, which
  `share2us agent revoke <device>` withdraws and `share2us agent allowed` lists).

  Injected runs are **guardrailed by default, with no setup**: pushing,
  deleting, and outbound network are blocked, and a remote prompt can never edit
  your rules or your Claude settings. Write a plain-text `.s2u.rules` (start one
  with `share2us setup`) to block more, or opt out per item with a line like
  `allow network`. `share2us agent rules` shows which of your rules are hard
  enforced and which are advisory, and how each tool enforces them.

  Requires a Pro or Max plan, and is off unless you pass `--agent-bridge`.

- `share2us daemon` can now run **LAN receive without an account**: start it
  while logged out to receive account-free LAN transfers (unknown senders are
  still declined). Log in to also receive account device shares.

- Background service: `share2us daemon install` runs an optional, off-by-default
  per-user service that keeps receiving device and LAN shares (with desktop
  notifications) while no terminal or app is open, and refreshes the trusted-
  device list and checks for updates on a schedule. `share2us daemon
  run|status|stop|logs|uninstall` manage it. Linux (systemd --user) in this
  release, plus **macOS** (launchd LaunchAgent) — note that macOS support has
  not yet been exercised on a real Mac, so treat `daemon install` there as
  provisional and report anything that misbehaves. Windows to follow. Honors the
  same device-trust rules as
  the CLI: it never trusts a new device on its own, and unknown senders are
  declined.

## [20260904112641] - 2026-09-04

### Added
- Windows Package Manager: `winget install share2us.cli` (installs the `s2u` and
  `share2us` commands). An winget-installed `s2u update` points at
  `winget upgrade Share2Us.CLI` instead of self-replacing.

## [20260904061335] - 2026-09-04

### Security
- Trusting a device now shows its **safety number** (five groups of four
  digits, derived from the device key) in the prompt and in the verification
  email, to compare with `s2u lan id` on that device. The six-digit code stays
  for per-transfer prompts, but it is short enough for a determined attacker to
  forge a matching device; the safety number is not. `s2u lan id` and
  `s2u lan trusted list` print it too.

## [20260903182054] - 2026-09-03

### Removed
- The pre-verification local trust file (`lan_trusted.json`) is deleted at
  startup. Its entries were never confirmed with a code, so they are not
  migrated; trust each device again once (see README, "Trusting a device").

## [20260903164522] - 2026-09-03

### Security
- Trusting a nearby device now requires verification through your account
  (ADR-034). When you answer `t` (or use `discover --trust`), Share2Us emails a
  6-digit code to your account address (or asks for your authenticator code once
  you enrol one) and only then records the device — on your account, not in a
  local file. The list of trusted devices is signed by the server and synced to
  your signed-in machines; a hand-edited copy is ignored. This stops an
  automation or AI agent driving the CLI from trusting devices on its own.
  Devices you trusted before this release were never verified this way and are
  **not carried over**: trust them again once. Switching a device to "auto" also
  needs the code; switching back to "ask" and revoking do not. Trusting needs a
  signed-in interactive login: personal API tokens cannot trust.
- New: `s2u lan trusted reset` clears the cached list and pinned server key.

## [20260903161047] - 2026-09-03

### Changed
- Trusted devices now have a mode. When you answer `t` to trust a sender, the
  CLI asks "Ask before each transfer from this device?": **Y** (default) keeps a
  one-tap approval per file without the code compare; **n** saves its files
  automatically. Devices trusted before this release are treated as "ask".
  `s2u lan trusted list` shows the mode; `s2u lan trusted mode <fingerprint>
  ask|auto` changes it. `--receive` now honours trust too (it used to prompt
  trusted devices like strangers).
- Direct sends (`s2u <file> --dest=…`) now present the device identity and
  name, like broadcasts already did. Before, a direct sender was anonymous, so
  the receiver could never trust it, only accept once.

## [20260903150825] - 2026-09-03

### Added
- Debian/Ubuntu packages. `sudo apt install s2u` from the signed repository at
  https://apt.share2.us (suites `stable` and `beta`); `.deb` files are also
  attached to every GitHub release. An apt-installed `s2u update` prints the
  apt command instead of replacing the file dpkg owns.

## [20260903124432] - 2026-09-03

### Added
- `s2u update --channel beta` follows prerelease builds; `--channel stable`
  returns to stable releases. The choice is saved, so the passive update
  notice follows it too. `SHARE2US_UPDATE_CHANNEL=beta` overrides it for one
  run (CI). Stable users never see a beta.
- `s2u --receive` in open mode (`--no-password`) now asks before accepting each
  transfer, showing the sender, the file, and the sender's 6-digit verify code.
  Answer `t` to trust that device by its key, and future transfers from it are
  accepted without asking. `--yes` accepts without prompting. Modes that already
  authenticate the sender (`--password`, `--allow-ip`) are unchanged.
- `s2u --receive --keep` — one listener accepts many sequential transfers
  instead of exiting after the first.
- `s2u <file> --dest=… --resume` — an interrupted send restarts where it
  stopped rather than from zero. Opt-in: it costs a full read pass to hash the
  source before sending.

### Changed
- The LAN receive banner no longer prints the passphrase inside the sender
  command it tells you to copy. It advertises the bare `--password` flag, which
  prompts with terminal echo off, keeping the passphrase out of shell history
  and `ps` output.

### Fixed
- On Windows, a receiver kept advertising itself over mDNS while the firewall
  silently dropped its port — so another device could see it by name and then
  time out connecting, which looks like a broken feature rather than a missing
  firewall rule. `--receive`, `--broadcast` and `--serve` now notice when no
  inbound rule names the program and print the exact command to add one. It is
  advisory only: it never blocks the listener and never changes firewall state.
- `s2u --serve` no longer serves or lists dotfiles (`.env`, `.git/config`) from
  within a shared directory, and refuses to follow a symlink that points outside
  the served tree.

## [20260812102534] - 2026-08-12

Releases before this changelog existed. See the GitHub releases list for the
build history.
