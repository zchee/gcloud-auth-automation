# gcloud-auth-automation

`gcloud-login run` runs `gcloud auth login --update-adc` and does the two clicks
of that login for you: it picks your account on Google's account chooser and
presses "Allow" on the consent page. It does this in a dedicated Chrome profile
that is already signed in to your Google account, through the Chrome DevTools
Protocol.

## What it automates and what it does not

Automated:

- starting the dedicated Chrome (or using it when it already runs),
- opening the login URL that gcloud produces in a new tab of that Chrome,
- clicking the row of your account on the account chooser,
- clicking "Allow" on the consent page,
- closing the Chrome it started when gcloud is done.

Not automated, by design:

- typing anything: no password, no code, no key press of any kind,
- password pages and 2-Step Verification pages (any page under
  `accounts.google.com/v3/signin/challenge/`): the tool brings the tab to the
  front, prints `waiting for you in Chrome: sign-in challenge` and waits. After
  you finish there, it continues with the consent page,
- any page it does not recognise: it stops acting and hands the tab to you.
  Once it has handed the tab to you (a page it does not know for 30
  seconds, a click it refused or could not finish, including a press whose
  release could not be sent, or no change for 15 seconds after a click), it
  clicks nothing more in that run, not even
  "Allow" on a consent page that follows. A sign-in challenge is not such a
  hand-over: after you finish the challenge, it still clicks "Allow",
- `gcloud auth application-default login` and any other gcloud command that
  you do not pass yourself.

## Requirements

- macOS.
- Google Chrome at `/Applications/Google Chrome.app` (or pass `--chrome`).
- The Google Cloud CLI (`gcloud`) in `PATH` (or pass `--gcloud`).
- Go 1.27 or later to build.
- A dedicated Chrome profile directory, signed in once by hand. The default
  directory is `$HOME/.local/state/gcloud-login-chrome`.

### One-time setup of the dedicated profile

Start Chrome with the dedicated directory, without a debug port:

```sh
"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" --user-data-dir="$HOME/.local/state/gcloud-login-chrome" --no-first-run
```

Sign in to your Google account in that window, then quit that Chrome
(Command-Q). If you use a profile other than the default one inside the
directory, note its directory name (for example `Profile 1`) and pass it as
`--profile-directory`.

Do not keep that Chrome open when you run `gcloud-login`: a Chrome that has the
directory open without the debug port absorbs the new start, and the tool then
says so and falls back to the browser configured for gcloud (your `BROWSER` setting, otherwise the system default).

## Build and install

From the repository root:

```sh
go build -o gcloud-login .
```

To install into `$(go env GOPATH)/bin` under the name `gcloud-login`:

```sh
go build -o "$(go env GOPATH)/bin/gcloud-login" .
```

`go install` also works, but it names the binary after the module
(`gcloud-auth-automation`).

The path of the binary must not contain `"`, `\`, `:` or `%`, because gcloud's
Python reads it back from the `BROWSER` variable; the tool checks this and
falls back to the browser configured for gcloud (your `BROWSER` setting, otherwise the system default) otherwise.

## Usage

```sh
gcloud-login run --account you@example.com
```

Flags of `run`:

| Flag | Default | Meaning |
|---|---|---|
| `--account` | output of `gcloud config get-value account` | email address whose row is clicked on the chooser |
| `--user-data-dir` | `$HOME/.local/state/gcloud-login-chrome` | profile directory of the dedicated Chrome |
| `--profile-directory` | not passed | profile inside the directory, such as `Profile 1` |
| `--port` | `9333` | remote debugging port of the dedicated Chrome; `9222` is refused |
| `--chrome` | `/Applications/Google Chrome.app/Contents/MacOS/Google Chrome` | Chrome executable |
| `--gcloud` | `gcloud` from `PATH` | gcloud executable |
| `--timeout` | `15m` | time limit for the whole run, including the time you spend on password and 2-Step Verification pages; there is no separate time limit. When it expires, the cleanup still runs: gcloud gets 5 seconds after SIGTERM; at the same time the tool stops working on the tab (a last read of the tab, up to 2 seconds, then leaving the tab, up to 5 seconds when Chrome does not answer) or lets a system-browser launch already under way finish (up to 10 seconds); then a Chrome this run started gets a grace deadline of 10 seconds to close, its helper processes included, before it is killed. These waits add up to about 20 seconds after the limit; dropping the DevTools connection, waiting for a killed Chrome to exit and up to 2 seconds for its killed helper processes come on top of them |
| `--login-hint` | off | add `login_hint=<account>` to the login URL |
| `--keep-chrome` | off | leave a Chrome that this run started open |

Arguments after `--` replace the gcloud arguments, which default to
`auth login --update-adc`:

```sh
gcloud-login run --account you@example.com -- auth login --update-adc --verbosity=info
```

The exit code is gcloud's exit code. An interrupt (Ctrl-C or SIGTERM) gives
130; the overall timeout, also while the tool looks up the account, gives 1;
a closed login tab gives 1, with the exceptions described under "When
something goes wrong"; a profile that another `gcloud-login run` is
using gives 2, and so does a lock path that is a symbolic link or not a
regular file. Before it exits the tool prints one summary line, for example:

```text
gcloud-login: account click: yes; allow click: yes; waited for you: no; handed to you: no; chrome: started and closed
```

`handed to you: yes` means that the tool handed the tab to you during the
run and clicked nothing after that.

Only one `gcloud-login run` at a time can use a profile directory. The run
holds an exclusive lock on the file `<user-data-dir>.lock` next to the
directory (for the default, `$HOME/.local/state/gcloud-login-chrome.lock`)
until it exits. The lock file is placed next to the real directory, after
symbolic links are resolved, so two spellings of one directory (through a
symbolic link, with a trailing slash or with `..`) share one lock. A second
run prints `another gcloud-login run is using this profile` and exits 2
without starting gcloud. If the lock path holds a symbolic link or anything
other than a regular file, the run does not follow it, prints `the profile
lock is a symbolic link or not a regular file; remove it` and exits 2.

All of the tool's own lines go to stderr, and all of them except the usage
text start with `gcloud-login: `; stdout is gcloud's.

`gcloud-login open URL` is the command gcloud runs as its browser during
`run`. It is not meant to be run by hand.

## How it works

1. `run` takes the profile lock, then checks the debug port. When something
   listens on `127.0.0.1:<port>`, it is used only if it is the dedicated
   Chrome: its command line, read through the DevTools Protocol (or, if
   Chrome leaves that empty, from the single process that listens on the
   port), must name the configured profile directory and port. In the second
   case the executable of that process, as macOS reports it (`lsof`), not as
   the process names itself in its arguments, must also be the configured
   `--chrome`, compared after symbolic links are resolved. Otherwise `run` starts the
   Chrome binary itself with `--user-data-dir`, the optional
   `--profile-directory`, `--remote-debugging-port` and `--no-first-run`, and
   no other flag. That Chrome counts as started by this run only if the
   process listening on the port is the process `run` spawned; this is checked
   with `lsof` before every request to the port and once more right before the
   DevTools connection. If it is another process at any of these checks (the
   start was absorbed by a running Chrome, or something else took the port),
   `run` sends it nothing, stops only the process it spawned, and falls back
   as described below. Then it checks the identity the same way.
2. It starts gcloud with `BROWSER` set to `"<this program>" open %s` and the
   path of a private unix socket in `GCLOUD_LOGIN_SOCK`.
3. gcloud's Python runs `gcloud-login open <url>`, which checks the URL and
   passes it over the socket (mode 0600, in a directory with mode 0700). `run`
   checks it again and acknowledges it before it does anything with it; if
   the acknowledgement cannot be written, `run` drops the URL. Whenever the
   hand-off fails, `gcloud-login open` exits 1 and gcloud's Python tries the
   next browser it knows, which on macOS is the system default browser. Your
   own `BROWSER` setting is not used then: it applies only when gcloud runs
   without the tool's override. Only
   `https://accounts.google.com/o/oauth2/auth` is accepted, with gcloud's own
   `client_id`, `response_type=code`, a `redirect_uri` of
   `http://localhost:<8085-8185>/`, and no parameter other than
   `response_type`, `client_id`, `redirect_uri`, `scope`, `state`,
   `access_type` (only `offline`), `code_challenge` and
   `code_challenge_method` (only `S256`), each at most once. `scope` must
   contain `https://www.googleapis.com/auth/cloud-platform` and nothing outside
   the scopes of `gcloud auth login`: `openid`, `userinfo.email`,
   `cloud-platform`, `appengine.admin`, `sqlservice.login`, `compute` and
   `accounts.reauth` (all under `https://www.googleapis.com/auth/` except
   `openid`). Any other parameter, such as `prompt`, `login_hint`,
   `token_usage` or `include_granted_scopes`, makes the tool refuse the URL,
   and gcloud's Python then tries the system default browser. `login_hint` is
   added only by the
   tool itself, after the check, when you pass `--login-hint`. The same URL
   delivered twice is acknowledged once more and ignored; a different second
   URL is refused.

   So `gcloud auth login --enable-gdrive-access`, which adds the Google Drive
   scope, is refused by the check, and gcloud's Python then tries the system
   default browser.
4. `run` opens the URL in a new tab of the dedicated Chrome and reads the tab's
   URL four times a second. It clicks the account row on
   `/v3/signin/accountchooser` and "Allow" on `/signin/oauth/v3/consent`, each
   at most once per run, and nothing anywhere else.
5. A click goes through a fixed sequence: exactly one visible element must
   match; it is scrolled into view; the mouse moves to its centre; after 100 ms
   the centre must not have moved by more than 2 pixels; the element (or a
   child of it) must be the topmost element at that point; the tab must still
   be the one this run created and show the same host and path; and at least
   2 seconds must be left before the overall time limit. Only then are the
   press and the release sent. A click refused at any step is not retried.
6. When gcloud exits, `run` closes the Chrome it started: it sends
   `Browser.close` on a DevTools connection of its own, or SIGTERM when that
   command cannot be sent or Chrome refuses it. Before the command it checks
   with `lsof` that the process it started still listens on the debug port.
   Its `lsof` and `ps` checks run in a process group of their own, so that a
   Ctrl-C at the terminal, which reaches every process of the terminal's
   foreground group, does not end a check and turn `Browser.close` into
   SIGTERM. A check process that a Ctrl-C still ends, because it came in the
   instant before the process left that group, is run again, up to three runs
   in all and only while the time allowed for the step has not run out. A
   Chrome whose exit the tool has already seen gets neither, while one that
   quit just before the tool noticed can still be sent SIGTERM, which is
   harmless because the tool has not collected its exit status yet, so its
   process id is still its own. On
   `Browser.close` Chrome shuts down as when you quit it from its menu: it
   ends its helper processes, saves the profile and exits (about a second
   with a fresh profile). On SIGTERM it exits within
   tens of milliseconds and records the session as ended, but its renderer
   processes can run on for seconds, and it leaves files behind (see Known
   limits); the summary then says `started; sent SIGTERM because
   Browser.close failed:` followed by the step that failed and the Go type of
   its error, instead of `started and closed`. The request, the wait for Chrome to exit and the wait for its
   helper processes to end share one 10-second grace deadline. When Chrome
   or any of its helpers still runs by then, Chrome's whole process group is
   killed and the run counts as `killed after it did not close within 10s`;
   the tool then waits for Chrome to exit and up to 2 more seconds for the
   helpers. The 10 seconds are the time Chrome gets to exit on its own, not a
   limit on the whole step: dropping the tool's DevTools connection, which
   comes before the request, and the waits after a kill are not counted in
   them. The tool collects Chrome's exit status only after its last signal
   to Chrome or its process group, so that no signal can reach another
   process that was given Chrome's process id. If the tool loses its watch
   on Chrome's exit, it kills Chrome's process group at once, and the summary
   says `started; closing failed` followed by the Go type of the error.
   A Chrome that was already running stays; only the
   tab this run created is closed, and only when gcloud succeeded and the tab
   reached gcloud's listener.

## When something goes wrong

- Before gcloud starts (the port is taken by something else, the identity
  check fails, Chrome cannot start or the tool cannot watch the started
  Chrome for its exit), the tool prints one line saying why, and
  gcloud runs with the browser configured for gcloud (your `BROWSER` setting, otherwise the system default), as it would without the tool.
- When Chrome answers that it cannot create the tab, the tool opens the login
  URL with `open(1)`, that is in the system default browser. Right before it
  starts `open(1)` it checks whether it has registered gcloud's exit, an
  interrupt or the overall timeout, and it starts nothing once it has. An
  exit, interrupt or timeout that it has not registered by that check does
  not prevent the start, and `open(1)` then gets up to 10 seconds to finish.
  When Chrome does not answer the request to create the tab (the connection
  was lost, or the run was interrupted, timed out or gcloud exited
  meanwhile), a tab may exist, so the tool opens no other browser and prints
  a line saying so; finish the login in Chrome or open the URL gcloud
  printed.
- After the tab exists, the tool never opens a second browser for the same
  login. It stops acting, brings the tab to the front and prints what happened,
  for example `stopped at <host/path>; finish in the browser` after 30 seconds
  on a page it does not know, or `no change after the click; finish in the
  browser` when a click changed nothing for 15 seconds. You finish the login in
  that tab; gcloud is still waiting.
- If you close the login tab, or Chrome quits, the login is aborted: the
  tool prints `the login tab was closed; login aborted`, sends gcloud SIGTERM
  (and kills it after 5 seconds), closes Chrome if this run started it, and
  exits 1. The tab is watched from the moment it exists until gcloud exits,
  also when the tool could not attach to it or has stopped clicking. The
  tool learns of a close only from its reads of the tab, about four times a
  second, or less often when Chrome is slow to answer. A single failed read
  of the tab is retried on the next check; the tab counts as closed when
  Chrome's list of tabs no longer has it, or when three reads in a row fail.
  Once the tool has recorded that a read saw the tab's address at gcloud's
  listener or its success page, closing it is not an abort: the tool takes
  that address as the sign that the redirect went to gcloud (it does not see
  gcloud's own HTTP exchange), and it waits for gcloud to exit. When the
  tool has printed `the login reached gcloud; the driver stops`, that record
  exists; the line is not printed in every run that has it. A tab closed after it
  reached gcloud's page but before a read saw it there still counts as
  closed, so the run is aborted although the redirect has reached gcloud,
  and exit 1 does not tell whether gcloud saved the credentials before
  SIGTERM reached it. Closing the tab before gcloud prints that you are
  logged in can therefore abort a login that would have completed: leave
  the tab open until gcloud exits. When the close is seen at about the time
  gcloud exits by itself, either outcome can be reported: the abort line and
  exit 1 although gcloud finished, or gcloud's own exit code without the
  abort line.
- On Ctrl-C the tool stops acting and gives gcloud 2 seconds to exit (the
  terminal sends Ctrl-C to gcloud as well), then sends gcloud SIGINT itself,
  waits 3 more seconds and kills it. On SIGTERM it passes the signal to gcloud
  at once and kills it after 5 seconds. These steps start as soon as the
  signal arrives, while the tool stops working on the tab, so a Chrome that
  does not answer cannot delay them. Another Ctrl-C during this cleanup
  does not cut it short, and does not keep the tool from closing a Chrome it
  started with `Browser.close`. It leaves the tab open, and closes Chrome
  only if this run started it.

## Security notes

- A debug port on a signed-in profile lets every local process act as you in
  that browser. So the dedicated Chrome runs only for the login and is closed
  afterwards (unless you pass `--keep-chrome` or it was already running).
- The tool never uses port 9222, which the everyday Chrome uses for its
  approval-mode debugging, and it never connects to a websocket address other
  than `127.0.0.1` on the configured port.
- It clicks only in the tab it created, only on the two known paths, and
  only after it opened that tab with a URL that passed the check in step 3:
  gcloud's own `client_id` and a `redirect_uri` on `localhost` with a port
  in 8085-8185. It recognises the chooser and the consent page by host and
  path alone and does not compare their query or content with gcloud's
  client or request. So when the tab is taken to another OAuth request
  before a click, for example by a URL typed into it or by an extension,
  the tool can click the account row and "Allow" for that request, and the
  authorization code then goes to that request's redirect address. The tool
  also does not check which process wrote the URL to the hand-off socket:
  it takes the first URL that passes the check from any process of your
  user that reaches the socket.
- The tool's own output never contains a URL query, a fragment, page text or an
  attribute value: URLs are shown as host and path only (host only for
  loopback addresses), and errors from the network, the URL parser and the
  DevTools Protocol are shown as a fixed text with the Go error type. Errors
  from the operating system while the tool prepares the run, such as a wrong
  `--chrome` or `--gcloud` path, keep the system's message, which can name a
  path; they arise before the gcloud login command is started, or when it
  cannot be started, so no login URL exists yet. Note that gcloud itself
  prints the full authorization URL to stderr ("Your browser has been opened
  to visit: ..."); that line is gcloud's, not this tool's. It holds the
  request parameters such as `state`, not the authorization code.

## Known limits

- The paths and selectors (`div[role="link"][data-identifier="<account>"]` on
  the chooser, `#submit_approve_access button` on the consent page) are
  Google's and can change. When they do, the tool refuses the click and hands
  the tab to you; it does not guess.
- When it attaches to the tab, the chromedp library evaluates one expression
  (`self`) in the page to tell a page from a worker. Everything else the tool
  reads from a page runs in an isolated world that the page's scripts cannot
  see, and the Runtime domain stays disabled.
- It does not read button labels, so the UI language of the Google pages does
  not matter. It is built for one user on one Mac.
- The re-verification flow (password and phone prompt) followed by an
  automated "Allow" has not been run against Google yet.
- When Chrome has to be closed with SIGTERM because `Browser.close` could not
  be sent or Chrome refused it (the summary then says `started; sent SIGTERM
  because Browser.close failed: ...`), it leaves `SingletonLock`,
  `SingletonSocket` and `SingletonCookie` in the profile directory and a
  `com.google.Chrome.*` directory under `$TMPDIR`. The tool does not delete
  Chrome's files. The next start of the
  dedicated Chrome replaces the three entries; the directories under
  `$TMPDIR` stay, one per such close.
- If the tool itself is killed with SIGKILL, or crashes before its cleanup
  runs, the Chrome it started keeps running with its debug port open, and any
  process of the same user can drive that Chrome through the port until it is
  quit. `pgrep -f -- '--user-data-dir=.*/gcloud-login-chrome'` lists the
  processes of that Chrome (for the default profile directory); quitting that
  Chrome ends it.
