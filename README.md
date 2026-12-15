# IPTV Steady

**Your movie froze again and only reloading fixes it? IPTV Steady sits between your players and your Xtream accounts, and repairs the stream while the player keeps going.**

One Go binary, no database, built for small private groups.

[![Latest release](https://img.shields.io/github/v/release/andresayac/iptv-steady)](https://github.com/andresayac/iptv-steady/releases/latest)
[![Go version](https://img.shields.io/github/go-mod/go-version/andresayac/iptv-steady)](go.mod)
[![License: MIT](https://img.shields.io/github/license/andresayac/iptv-steady)](LICENSE)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/freeze-dark.svg">
  <img alt="Line chart of playback over 60 seconds. Directly from the provider, the movie freezes at second 30 and never continues. Through IPTV Steady it reaches second 60 without pausing, even though the same fault hit it at second 15 and was repaired by second 20." src="docs/images/freeze-light.svg">
</picture>

## The problem

This project started with something that kept happening at night: a movie would freeze for a long time, sometimes it never came back, and the only way out was to go back and load it again. It happened with the providers' own lists too, so the player was not to blame.

What goes wrong is simple. The provider keeps the connection open but stops sending video. No error reaches the player, so it just waits. Reloading works because it opens a new connection.

IPTV Steady does that reload for you, in seconds, from the exact byte the player needs next. If you have several accounts, it can also continue on another one that holds the same file.

## Does this happen to you?

| What you see | Does it help? |
|---|---|
| A movie or episode freezes and only reloading fixes it | **Yes.** This is what it was built for |
| Playback dies when one provider has a bad night | **Yes**, if another of your accounts has the same file |
| Lists take forever to open in your app | **Yes.** They come from memory and are a fraction of the size |
| The same film appears again and again across accounts | **Mostly.** The same name and year, the same poster, or the same TMDB title become one entry |
| Categories are a mess of repeated names | **Yes.** Rename, join and pin them from the configuration |
| A live channel cuts out now and then | **Partly.** It reconnects in seconds and switches account, but the video between the two connections is lost |
| A channel is offline at the provider | **Only** if another account carries it. Otherwise you get a quick error instead of a long wait |
| Your home internet or Wi-Fi is the slow part | **No.** That is between the server and you |
| Every account fails at the same time | **No.** There is nothing left to switch to |

## How it works

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/how-it-works-dark.svg">
  <img alt="Diagram. Players connect to one IPTV Steady server, which reads ahead, watches every read, resumes at the exact byte, switches account only to a byte-identical copy and serves one clean catalog. One account has stopped sending, so video comes from another account that has the same file." src="docs/images/how-it-works-light.svg">
</picture>

When a provider misbehaves during a movie:

1. The server has already downloaded ahead of the player, up to `file.read_ahead` per stream.
2. If the provider sends nothing for `file.stall_timeout`, crawls below `file.slow_min_rate`, or with little video left sends less than the film needs, the connection is dropped and reopened at the exact next byte. The player keeps consuming the buffer. How long silence is tolerated follows the buffer: less when it is almost empty, more when it is full.

   With `file.reserve.hedge_after` set and the viewer about to run out of video, a connection silent that long is not waited out: the same copy opens again beside it at the next byte, if its account has a place to spare, and whichever sends first plays on. The other is closed.

   What the film needs is its size over the running time the provider gives in its details, so a provider sending half of it is caught even once the buffer is empty and the player can only take what arrives. Without a running time, the proxy compares with what the player consumes. After slowness, a copy that is the same file on another account is tried before reconnecting to the slow one.
3. If that account keeps failing, playback continues on another account whose file has the same size and matches the last bytes delivered.
4. Without an identical copy, the proxy keeps trying for `file.recovery_budget` and then closes the stream, so the player shows an error instead of hanging forever.

A failed title never splices a different file into a stream, because the result would be corrupt.

### Accounts at their connection limit

Providers allow a few connections per account, and many keep counting a connection for some seconds after it closes. A player that opens a title, reads the index at its end and then seeks, or a TV that reopens a channel, can find the account full and be refused.

- With `upstream.busy_wait` set, a provider that answers it is busy is asked again after the wait it gives, instead of the start failing. Busy answers are HTTP 429, 503 and 509, and a channel that answers nothing at all. Meanwhile copies on other accounts go first, and busy answers never open the circuit breaker.
- An account's `release_lag` tells how long its provider keeps counting a closed connection. Until then the connection still takes one of the account's places, so a new one waits for its place rather than being refused. Some providers free a channel's place sooner than a film's: `live_release_lag` sets the lag for channels. The account's places are its `max_connections`, or what its provider reports.
- Players read a film in many requests. They close one and open the next a few seconds later, and some read only a few megabytes each time. With `file.linger`, the provider connection stays open that long after a request ends, still reading ahead. The same player's next request for the same title plays on from it at once, without a new connection, when the request starts at a byte the connection holds or at one of the last 8 MiB it delivered. A request elsewhere in the film closes the kept connection first. When another stream needs the account's place, a kept connection gives it up. Each request's `watched` event records the range the player asked for and whether a kept connection served it.
- When the provider counts more connections than this server holds, the log says so: `account connections` shows both whenever they change. A line shared with other people shows up there.

### Live channels

- A channel silent for `live.stall_timeout` is reopened, on its account or on another that carries it, for up to `live.reconnect_budget`. Players hold only a few seconds of live video, so the example waits 5 seconds.
- Everyone watching a channel shares one provider connection. A second viewer of a channel already playing starts at once and takes no place on the account.
- With `live.linger`, that connection stays open for a while after the last viewer leaves. A TV that reopens the channel, or a viewer who zaps away and comes back, starts at once without opening a new connection, which the provider might refuse while it still counts the old one. When another stream needs the account's place, the idle channel gives it up first.
- With `live.backlog`, a viewer who joins a channel already playing first receives that much of its latest video, so the player fills its buffer at once.
- A reconnection never splits an MPEG-TS packet: the old connection's last partial packet is dropped and the new one starts at a packet boundary. The video between the two connections is lost, because live cannot resume at a byte.
- A viewer who falls far behind the channel is dropped, so it never holds the others back. Its player reconnects.

### Which copy plays first

When several accounts carry a title, the best copy plays first:

1. **Quality decides first.** The scores in `catalog.copy_traits` rank the copies: Latin American Spanish over subtitles, anything over CAM.
2. **Then how each account has really played at that hour.** Pauses, interruptions and lost streams count against the account that caused them, per GB it delivered and by hour of the day, and old trouble fades. A provider that crawls at 3 a.m. loses 3 a.m., and keeps most of its afternoon.
3. That record adds at most `ranking.weight` points to a copy, 15 in the example. An account that plays better can overturn a small difference in quality, such as a `1080p` tag worth 5, but never a large one: a CAM copy never wins by playing smoothly.
4. **Among copies of a film with the same quality, the richest one its account can carry.** Two copies with the same tags can differ a lot: 0.4 GB against 3.1 GB for the same film. A copy's bitrate is its size over the film's running time. An account carries a copy when it usually sends at least 1.5 times that bitrate. First come the copies within 80% of the richest copy an account carries, in the order of points 1 to 3. Then come the other copies their accounts carry, richest first. Last come copies their accounts usually send too slowly.

Step 4 learns what it needs on its own:

- **The size of each copy.** When a viewer opens a film's page, the proxy asks each copy that could play first for its first byte. It asks one copy at a time, only on accounts with a connection to spare. This also finds the dead links before play.
- **The usual speed of each account.** This is the median of its last 15 film connections. Each connection is measured while the proxy only waits on the provider, until the read-ahead first fills. It is saved in the `served` events, so a restart forgets nothing.

Until every copy's size and the running time are known, the copies keep the order of points 1 to 3. The one exception is a copy known to be too rich for its account. An account with fewer than 3 measured connections is trusted to carry anything.

When a movie or an episode starts and its first copy has not answered after `file.race_after`, the next one that could have ranked first opens beside it, on another account, and the first to answer plays; the other is closed at once. The viewer waits `race_after` plus the other copy's answer instead of the whole wait, and the slow account is charged `race_after`, so the ranking learns it. A race uses a second connection for a moment, and never while a viewer reads on in a file already playing. Channels do not race yet.

A new account is trusted until it has played about `ranking.trial` of video, so it is tried right away wherever its copy is as good as the others, and keeps its place only if it plays well. Restarting forgets nothing: the record is rebuilt from the saved events. An account whose provider reports the login refused or expired goes last, whatever its record. With `weight: 0`, copies follow their quality and then the order of the accounts.

## Measured results

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/results-dark.svg">
  <img alt="Six measured results. Resumed in 0.8 seconds with identical bytes. Longest viewer wait of 0.12 seconds at a 4 Mbps pace. Resumed in 2.2 seconds on a provider whose links expire. Movie list of 2.1 MB instead of 60 MB. 38,188 unique movies out of 111,027 entries. Offline channels reported in 1 to 1.6 seconds instead of 20." src="docs/images/results-light.svg">
</picture>

The chart at the top ran the real relay code with its default settings against a local test provider. The first row above comes from real accounts with faults injected on purpose, and every run was compared byte by byte with a direct download. The second row comes from one real deployment. Your providers will give different numbers.

## Get started

### 1. Get the program

On Linux x86-64:

```sh
curl -fsSL https://github.com/andresayac/iptv-steady/releases/latest/download/iptv-steady_linux_amd64.tar.gz | tar -xz
cd iptv-steady
```

ARM Linux and Windows builds are on the [releases page](https://github.com/andresayac/iptv-steady/releases/latest). To build from source you need Go 1.26: `go build -o iptv-steady ./cmd/iptv-steady`.

### 2. Add your accounts

```sh
cp .env.example .env
cp config.example.yaml config.yaml
```

Open `.env` and fill in who may connect and which accounts to use:

```ini
LISTEN=:8095

PROXY_USER=viewer
PROXY_PASSWORD=change-me

PROVIDER_ONE_URL=https://provider-one.example:2087
PROVIDER_ONE_USER=user
PROVIDER_ONE_PASSWORD=password
```

Each account also needs its block under `accounts:` in `config.yaml`. Add a block for a third account, or remove one if you only have one. A single account still gets the repairs; only switching account needs a second one.

With the web panel on (step 6), you can leave `users:` and `accounts:` out instead, and add both from the panel.

### 3. Start it

```sh
./iptv-steady sync     # download the catalogs once and print a summary
./iptv-steady serve
```

### 4. Connect your player

In any app with an Xtream Codes login:

| Field | Value |
|---|---|
| Server | `http://your-server:8095` |
| Username | `PROXY_USER` from `.env`, or a user made in the panel |
| Password | `PROXY_PASSWORD` from `.env`, or that user's |

If your app only takes a playlist, use `http://your-server:8095/get.php?username=USER&password=PASSWORD&type=m3u_plus`.

### 5. See what it rescued

```sh
./iptv-steady -days 1 report
```

The report groups interruptions and repairs by hour, account and player. Example:

```text
Events: 18, interruptions: 7, recovered: 7, gave up: 0, dead links: 2, pauses: 1

Hour
       interrupted  recovered  gave up  dead links  avg recovery ms  pauses  paused s  GB   interrupted/GB
21:00  5            5          0        1           812              1       4         2.6  1.9
22:00  2            2          0        1           640              0       0         1.4  1.4
```

An interruption is a problem with the provider, and most are repaired without the viewer noticing. A pause is time the player spent waiting with nothing left to receive. `interrupted/GB` compares accounts fairly, whichever one carries the most traffic.

A `Starts` table follows, by account: how long viewers waited for the first data of a channel, or of a title played from its beginning. It shows the median, the time 90% of starts stay under, and the slowest. A `Viewers` table shows what each user received and for how long, by section, and how many times a device was turned away over the user's `max_connections`.

The report ends with the ranking the server uses right now: for movies and for channels, each account's recent GB, seconds of waiting per GB, and the points it adds to its copies at each hour of the day. For movies, it also shows the speed each account usually sends at. An account that has not played yet shows full points, and no speed until it has played 3 films.

| Command | Purpose |
|---|---|
| `serve` | Start the proxy (default) |
| `sync` | Download every catalog once and print a summary |
| `report` | Summarize interruptions and rescues |
| `probe` | Open every account's copy of random movies and compare them |

`-config` selects the configuration file and `-days` the period covered by `report`. Both go before the command.

### 6. Watch it from a browser

With an admin login in the configuration, the server shows a panel at `/admin`:

```yaml
admin:
  username: ${ADMIN_USER}
  password: ${ADMIN_PASSWORD}   # at least 12 characters
```

- **Now**, updated every 3 seconds: who watches what, on which account, for how long, at what speed, how much is read ahead and where in the file, and whether it is playing or being repaired. Each account shows the connections held here, those its provider still counts after they closed, what the provider itself counts, when the login expires, and whether it is busy, full or has its circuit breaker open. Channels open at a provider show how many viewers share them, or that nobody watches and they are kept for a viewer who comes back.
- **Users**: make, change, turn off and delete the logins players use. Each one has a password, how many devices may play at once, the accounts it may use, the sections it sees, a last day and a note. A user limited to some accounts sees only the titles those accounts carry, under the numbers everyone sees, and plays only their copies. Turning a user off, or reaching their last day, stops what they play: their player is told the login is `Disabled` or `Expired`, and streams answer HTTP 403. Changing a user's password, accounts or sections makes their player connect again. **Copy access** gives the server, login and playlist address to send to the viewer.
- **Accounts**: add, change, reorder, turn off and delete provider logins while the proxy keeps serving. A new or changed login reads its catalog at once, and **Read now** reads one again. Each account can have a tag, shown after the name of every channel it carries: `Caracol TV [P1+P2]`. Passwords are never shown: leave the field empty to keep the saved one. An account cannot be deleted while a user may use only that one.
- **Usage**, for today, 7 or 30 days, by user and by account: what each user received and how long they watched, the data each account delivered, interruptions per GB, viewer pauses, lost streams, busy answers and how long starts took. A chart shows the data from providers per day, by account or by user, and players and the titles that took the most data have their own tables.
- **Problems**: every event of the period, newest first, filtered by kind, user, account or text.

The panel asks for the admin login only; viewers' logins do not open it. It is off without an admin login. It shows what every viewer watches, so serve it over HTTPS only.

The panel keeps users and accounts in the data directory, in `users.json` and `accounts.json`, which only the service's user can read. The first time it runs, it copies them from `config.yaml`, with each account's tag from `catalog.channel_tags`. From then on the panel manages them, and the `users`, `accounts` and `channel_tags` of `config.yaml` are no longer read, even with the panel turned off again. To go back to the configuration's, stop the service and delete both files. Without an admin login nothing is saved there, and `config.yaml` lists them as before.

### Compare your providers

```sh
./iptv-steady -titles 10 probe
```

`probe` picks random movies that more than one of your accounts holds, from the saved catalog, and opens each account's copy, one at a time. For each copy it shows:

- how long the provider takes to answer, and which server sent the film: `panel`, or the host the provider redirected to
- how fast the film arrives in the first quarter of the reading, after it, and overall, against what the copy needs: its size over its running time. When a provider gives no running time, another account's copy lends its own, marked with `*`
- its picture size, whether two accounts hold the very same file, and whether the copy is too small to be the film, like a trailer

It ends with how often choosing another copy would have helped. Each copy is read for `-reading` (20 seconds) and at most 64 MiB, so ten movies take about ten minutes; `-seed` repeats a run on the same movies.

Run it on the server, where the proxy runs: some providers lock an account to the address that uses it. An account whose provider reports every connection in use is skipped, so viewers keep theirs.

## Run it on a server

From the folder with the program and your `config.yaml` and `.env`:

```sh
sudo useradd --system --home-dir /opt/iptv-steady --shell /usr/sbin/nologin iptv-steady
sudo mkdir -p /opt/iptv-steady/data
sudo cp iptv-steady config.yaml .env /opt/iptv-steady/
sudo chown -R iptv-steady:iptv-steady /opt/iptv-steady
sudo chmod 600 /opt/iptv-steady/config.yaml /opt/iptv-steady/.env
sudo cp deploy/iptv-steady.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now iptv-steady
sudo journalctl -u iptv-steady -n 10 --no-pager
```

The log should show a `listening` line. If the port is taken, the service stops and logs the error.

Put a reverse proxy in front for HTTPS, set `PUBLIC_URL` and bind `LISTEN` to localhost. Disable response buffering there, or the rescue buffer will not work as intended; `deploy/nginx.conf.example` shows how. Behind Cloudflare, keep the DNS record unproxied so video does not pass through its CDN.

### Players in web pages

A player that runs in a web page reads lists, the guide, streams and artwork with the page's own requests, and its browser lets it read an answer only when the answer names the page's site. The proxy does so for pages of any site, so a player served from another address works as is. `server.cors` limits that to some sites (`https://player.example.com`, or `https://*.example.com` for its subdomains), lets pages send cookies or an HTTP login, or allows more request headers. If your reverse proxy adds CORS headers itself, set `server.cors.off: true`: browsers refuse an answer that carries them twice.

Logos, covers and backdrops come from your providers' image hosts, and few of those let pages of other sites read them. With `PUBLIC_URL` set, lists, details and playlists asked for by a web page name that artwork on this server instead, under `/art/`, and the proxy fetches each image from its host. Players outside a browser keep fetching artwork from its host. `server.proxy_images: all` does it for every player, and `off` for none. The proxy fetches artwork only from hosts the catalog or a title's details name, only images, up to 20 MiB, and never from its own machine or network. The server keeps each image it read in `art` in the data directory, up to 2 GiB, dropping those shown least recently first, and browsers keep it a day. Some image hosts cut images off after a few seconds: the server resumes such an image where it stopped, for up to 2 minutes, and goes on reading it when the viewer leaves, so it is there the next time. Until an image is whole, the page gets an error rather than part of it. An image that could not be read is refused at once for the next 30 minutes, or for a minute when its host only said it was busy. The server reads up to 16 images from one host at a time; a viewer past that waits up to 30 seconds for a reading to end, and then gets HTTP 503 with `Retry-After`. The guide at `/xmltv.php` keeps the channel icons its providers give.

## Configuration

`config.yaml`, copied from `config.example.yaml`, holds all behavior. Secrets live in `.env` and are referenced as `${NAME}`. Accounts are listed in order of preference, which settles ties between copies. Neither file is committed.

| Section | Controls |
|---|---|
| `server` | Address, public address, timeouts, which web pages may read the answers (`cors`), and artwork through the proxy for web pages (`proxy_images`) |
| `users` | Who may connect, and on how many devices each may play at once (`max_connections`, 0 for no limit). A device is a player at one address: zapping or the many requests of one film count once. A device keeps its place 30 seconds after its last stream ends, so a player that reopens is never shut out, and a device over the limit gets HTTP 403. Behind a reverse proxy, pass the viewer's address in `X-Real-IP`. A user may also have `accounts`, `sections`, `expires_at`, `note` and `disabled`, as in the panel. Once the panel has run, it manages users instead |
| `admin` | The login of the panel at `/admin`. Without one the panel is off |
| `accounts` | Provider logins, in order of preference: address, login, `max_connections` (0 to use what the provider reports), `sections`, `release_lag`, `live_release_lag`, `tag` and `disabled`. Once the panel has run, it manages accounts instead |
| `file` | Movies and episodes: read-ahead, racing slow starts, stall detection, reactions by buffered video, retries, recovery budget |
| `live` | Channels: stall detection, reconnection, and the connection viewers share (`linger`, `backlog`) |
| `upstream` | Timeouts, account polling, circuit breaker, how long to wait for an account that is busy for a moment |
| `catalog.filters` | What to hide. Adult content is blocked by default |
| `catalog.original_names` | Keep names and categories as providers send them |
| `catalog.merge` | Which sections join the copies of a title into one entry, and whether channels join across accounts |
| `catalog.identity` | How titles are recognized as the same |
| `catalog.categories` | Category names, joining and order, and titles moved by name, shared or per section |
| `catalog.copy_traits` | Which copy of a title plays first, and labels such as `[CAM]` |
| `catalog.channel_tags` | Short tags after channel names, to show which accounts carry each channel. Read only until the panel first runs; then each account's `tag` |
| `catalog.avoid_artwork_hosts` | Image hosts a title takes its poster and backdrops from only when no other copy has them elsewhere, for hosts that serve images slowly or cut them off |
| `catalog.guide_ids` | Which guide id a channel looks up, for channels whose provider sends none or a wrong one |
| `catalog.tmdb` | A TMDB token, to find the TMDB title of each film and series for its artwork and synopsis, and to join copies named differently |
| `ranking` | How much each account's record at that hour weighs on which copy plays first |

Restart after changing the configuration. Users and accounts changed in the panel apply without one. Catalog rules apply right away from the saved catalogs, with no new requests to your providers, and channel numbers stay the same when you rename or join categories.

The proxy answers as soon as it starts. Rebuilding the catalog from the saved copies takes a few seconds. Until then, lists, details and streams answer HTTP 503 with `Retry-After`, so players keep what they already show and ask again. Logging in works at once.

### Common setups

Repairs during playback work the same way whatever you choose here. What changes is what the lists contain and how they look.

| You want | Set |
|---|---|
| Just the proxy, with one tidy catalog | Nothing: the defaults in `config.example.yaml` join duplicates and hide adult content |
| Only movies, or movies and series | `sections: [vod]` or `sections: [vod, series]` on each account |
| Adult content too | Empty `filters.block_content` and `honor_adult_flag: false` |
| One category gone | Its name in `filters.block_categories`. Titles that only appear there go with it |
| Some titles gone | A pattern in `filters.block_names`, which matches titles in every category |
| Each title once, named as your providers name it | `original_names: true` |
| Every provider entry as sent, nothing hidden | `original_names: true`, every `merge` section `false`, empty `filters` and `pinned` lists, and `honor_adult_flag: false` |

Adult content is recognized by category names and by the flag providers set on titles, never by title alone, so a film such as *Sex and the City* in an ordinary category stays.

With `original_names`, titles keep the name of their best copy and categories keep each provider's name and order. Categories join only when two providers name them identically, and pins still apply.

With merging off, each entry has a single copy, so playback can resume on the same account but not continue on another one. Lists also get longer: one deployment went from 38,188 movies to 111,025 entries.

Switching `original_names` keeps every movie and series number; a few channels may get new ones, because channels only join within identically named categories. Switching `merge` gives every title in that section a new number, and players lose their favorites and resume points for it. `merge.live_per_account` is gentler: when channels split by account, the account whose copy played first keeps each channel's number, so only the other accounts' channels get new ones.

A single account works with any of these. With merging on, the duplicates inside that account still join.

With `merge.series`, a series that a provider lists one season at a time, as *Ozark T1* and *Ozark T2*, shows as one series named without the season, together with the copies other providers list whole. Seasons join while their names and years fit one series: a provider may date each season by its own year or by the series' first, so *Doctor Who T2* of 2006 and of 2024 stay two series. Such providers usually give the whole series for any of its seasons, so opening the series asks them for one; when that one holds only its own season, the others are asked too, and episodes numbered as a first season take the season of their copy's name. Episodes keep the numbers players knew from the season they were opened in, so resume points survive the join.

### Adapt it to your providers and language

The code knows no language or country: every word it relies on comes from `config.yaml`. The example is tuned for Spanish-language providers in Latin America, so replace its word lists when yours use another language, and take the recipes below as a starting point.

| Settings with words in them | What they do |
|---|---|
| `identity.tag_words`, `trailing_words`, `stop_words`, `remove_patterns` | Strip quality, language and release tags from titles, so copies of the same film match |
| `categories.noise_words`, `aliases`, `pinned`, `uppercase_words`, `fallback`, `by_name` | Clean, join, rename and order categories, and move titles between them |
| `copy_traits` | Choose which copy plays first, and label titles such as `[CAM]` |
| `filters` | Hide categories or titles |

Patterns are case-insensitive [regular expressions](https://github.com/google/re2/wiki/Syntax), matched on text without accents. Aliases and pins work on a category's key: its name in lowercase, without accents, emoji, symbols or noise words, and without a trailing single digit. With the example's noise words, `⭐️VOD | COMEDIA 2` has the key `comedia`.

Restart after each change and look at the lists in your player. The catalog is rebuilt from the saved copies, so trying ideas costs your providers nothing.

**Providers in another language.** French, for example. Replace the Spanish aliases and pins too:

```yaml
catalog:
  identity:
    tag_words: [vf, vff, vfq, vostfr, truefrench, french, multi, hd, fhd, uhd, 4k, cam, hdcam, webrip, bluray, 1080p, 720p]
    trailing_words: [vf, vff, vostfr, truefrench, multi, hd, fhd, 4k]
    stop_words: [et, and]
  categories:
    noise_words: [vod, films, film, series, serie, chaines]
    fallback: Autres
  copy_traits:
    - { pattern: '\b(cam|hdcam)\b', score: -1000, label: CAM }
    - { pattern: '\bvostfr\b', score: -50, label: VOSTFR }
    - { pattern: '\bmulti\b', score: 30 }
    - { pattern: '\b(vf|vff|truefrench)\b', score: 20 }
```

**Your country's channels first**, without touching the order of movies:

```yaml
catalog:
  categories:
    sections:
      live:
        pinned: ['^colombia', 'deportes', '^uk']
```

**Join scattered categories, or rename one.** The left side is a key, the right side the name players show:

```yaml
catalog:
  categories:
    aliases:
      infantil: Kids
      infantiles: Kids
      cartoons: Kids
      dibujos animados: Kids
      estrenos: Premieres
```

**See which provider carries each channel.** Each channel's name shows the tags of the accounts that carry it, in the catalog's order of their copies (quality, then the order of `accounts`): `Caracol TV [P2]`, or `Caracol [P1+P2]` when the channel joins copies from both. Only the name changes, so channel numbers and favorites stay. Accounts without a tag show nothing. Set each account's tag in the panel, or in the configuration until the panel first runs:

```yaml
catalog:
  channel_tags:
    provider-one: P1
    provider-two: P2
```

**Give a user only some providers.** A user limited to some accounts sees the titles those accounts carry, with the same numbers as everyone else, and plays only their copies, even of a channel another viewer has open on another account. Choose the accounts in the panel, under the user's **Only these accounts**, or in the configuration until the panel first runs:

```yaml
users:
  - username: ${FAMILY_USER}
    password: ${FAMILY_PASSWORD}
    max_connections: 2
    accounts: [provider-two]
    sections: [live]
```

**Keep each provider's channels apart.** A channel then joins only the feeds of one account, so each account lists its own: `Caracol [P1]` and `Caracol [P2]` with the tags above. When a feed fails, playback moves to another feed of the same account, never to another provider. The account whose copy played first keeps each channel's number and favorites; the other accounts' channels get new numbers:

```yaml
catalog:
  merge:
    live_per_account: true
```

**Gather a family of channels in one category.** Providers scatter channels such as Win Sports across sports, international and country categories. Channels whose name matches a pattern move into the category you name, whatever category their provider lists them in, and keep their numbers. Names are matched without accents, rules are tried in order and the first match wins, and a section's rules come before the shared ones in `categories.by_name`:

```yaml
catalog:
  categories:
    sections:
      live:
        by_name:
          - pattern: '\bwin\s*(sports?\b|\+)'
            category: Colombia Deportes
```

**Give channels the guide they lack.** A provider without a guide sends its channels without a guide id, and some providers send the id of another channel. Such a channel, with no guide id or one the joined guide has no programmes for, takes on its own the id of a guide channel of the same name. A name counts without the words that tell a feed's quality or number (`HD`, `FHD`, `op2`) and without the country that qualifies it: in brackets (`Canal 13 (Chile)`), before a colon or bar (`Spain: AXN`, `ES | TCM`), or as a code at its end (`Neox ES`). That country, or one the channel's category names, must be the guide channel's, which the guide tells by its names or the code its id ends with (`Canal.1.co`). A channel that names no country is taken for a Latin American feed, and a guide channel for all Latin America fits a channel of any of its countries. So `Canal 1 (Costa Rica)` never takes the guide of `Canal 1` of Colombia, and `Canal 7` takes one only in a category that names its country. A country written into the name, as in `CNN Chile`, is part of it: `CNN` does not take that guide. The log says how many channels took the guide of their name each time the catalog is built. When that guesses wrong, or finds nothing, give the id yourself. Channels whose name matches a pattern look up the id you give in the joined guide at `/xmltv.php`, whose `<channel id="…">` elements list the ids. `category` limits a rule to categories whose key matches it, the first matching rule wins, and an empty id leaves a channel without a guide rather than with another channel's:

```yaml
catalog:
  guide_ids:
    - pattern: 'caracol.*internacional'
      category: '^colombia'
      id: caracolinternacional.co
    - pattern: '\bcaracol'
      category: '^colombia'
      id: caracolhd.co
    - pattern: '\bcali\s*tv'
      id: ''
```

**Hide countries or topics you never watch.** Titles that only appear in those categories go with them. For providers that write codes such as `UK | News`, use a pattern like `'^uk\s*\|'`:

```yaml
catalog:
  filters:
    block_categories: ['\b(peru|chile|ecuador)\b', 'radio']
```

**Keep only what you watch.** Everything is hidden except the categories you allow. This applies to every section, so allow your movie and series categories too:

```yaml
catalog:
  filters:
    block_content: ['.']
    allow_categories: ['colombia', 'deportes', 'estrenos', 'netflix']
```

**Remove noise.** `block_content` drops everything in matching categories, wherever it also appears; `block_names` drops titles by name:

```yaml
catalog:
  filters:
    block_content: ['adult', 'xxx', 'porn', 'karaoke']
    block_names: ['^\s*\(offline\)', '\bkaraoke\b', '\btrailer\b']
```

**Prefer the best copy.** Traits also apply to channels, so the HD copy of a channel can play before the SD one. Add them to your existing list:

```yaml
catalog:
  copy_traits:
    - { pattern: '\b(cam|hdcam|telesync)\b', score: -1000, label: CAM }
    - { pattern: '\b(fhd|1080p?)\b', score: 10 }
    - { pattern: '\bsd\b', score: -10 }
```

**Find films and series on TMDB.** Many providers give the TMDB id of a film only in its details, and some never do. The server keeps the id each provider's details give when a player opens a title, and with a TMDB token it looks up the others by name and year, at most 20 a second, newest first: about two requests a title, so the first time a catalog of 70,000 titles takes about two hours. A title takes the id only when TMDB has one title of that name, in Spanish or in its original language, from a year at most one apart; when several fit and one is from the title's own year, that one. When none fits, the first titles of the right years are read with every name TMDB knows them by, in every language and as alternative titles, so that a film named as in Spain is found while TMDB answers with its Mexican name; a name with a part in brackets is searched by each part too. A provider that lists each season as a series, as "Ozark T2", has it looked up as its series, which may come from up to two years a season earlier. Anything less certain, the title stays as it is, and it is looked up again after 30 days. On samples of 200 titles, 76% to 79% were found, and the rest were mostly karaoke, music and TV segments. Copies of one TMDB title join even when their providers name them in different languages, unless their years are further apart than `year_tolerance`. A title takes TMDB's poster and backdrop when it has none or only on a host in `avoid_artwork_hosts`, and TMDB's synopsis when it has none; lists and details give the id as `tmdb` and `tmdb_id`. What was found stays in `tmdb.json.gz` in the data directory. Get a token in your TMDB account settings, under API, put it in `.env` as `TMDB_API_KEY`, and add:

```yaml
catalog:
  tmdb:
    token: ${TMDB_API_KEY}
    language: es-MX
```

To see how many titles are found, and whether rightly, before the server looks them all up, `iptv-steady -titles 200 tmdb` looks up random titles and prints what each was found to be, without keeping anything. The server logs how many films and series it knows on TMDB each time it builds the catalog.

**Movies from one account, channels from another.** Each account publishes only its sections:

```yaml
accounts:
  - name: films
    url: ${FILMS_URL}
    username: ${FILMS_USER}
    password: ${FILMS_PASSWORD}
    sections: [vod, series]
  - name: television
    url: ${TV_URL}
    username: ${TV_USER}
    password: ${TV_PASSWORD}
    sections: [live]
```

## Limits

- A provider failure can only be hidden while another attempt succeeds. If every account fails at once, playback stops.
- Problems between this server and the viewer are outside its reach. On Linux, enabling BBR helps over long distances:
  `sysctl -w net.core.default_qdisc=fq net.ipv4.tcp_congestion_control=bbr`.
- Live channels reconnect and switch accounts, but play without a delay buffer: the video between two connections is lost, and a pause longer than the player's own buffer shows.
- Channels requested as HLS, or that answer a `.ts` request with an HLS playlist, are relayed playlist by playlist. Every address in the provider's playlist becomes a sealed name on this server that only the viewer it was given to can use, so players never see the provider's address or credentials. These channels do not switch accounts while playing and do not show in the web panel. The proxy does not count them against an account's connections, though the provider does. The key that seals these names is kept in `hls.key` in the data directory, so a player watching such a channel carries on through a restart. Deleting the file ends every name given so far.
- Identity is based on names, years, posters and, when known, TMDB ids. The same film under unrelated names stays duplicated unless TMDB knows both copies, and so does a film one provider dates two years or more away from the others. A title never spans more years than `year_tolerance`, so films that share a name stay apart, and the editions of an annual event stay apart when their names end in the year, as in *WWE Royal Rumble 2020*. Channels join when their names match within a category, and a + after a word counts, so *Win Sports+* stays apart from *Win Sports*.
- A title appears only in the first category its provider gives it, even when the provider lists it in several.
- The guide at `/xmltv.php` joins the guides of every account whose guide lists programmes, read again every 6 hours. A channel takes its programmes from the first account whose guide has them, and an account whose guide fails keeps its last good one. Players asking for a channel's next programmes get them from that guide too. An account that publishes no channels (`sections` without `live`) is not asked for its guide. A channel shows programmes only when its guide id is in one of those guides, or when the name of a channel there is its own: see `guide_ids`. Catch-up is not supported.

## Scale

Built and tested for small private groups, about 4 concurrent viewers on one server. Each relayed stream uses server bandwidth and a bounded memory buffer; larger deployments need their own capacity planning and testing.

This software provides no content: you are responsible for your accounts and for your providers' terms and connection limits.

## Planned

- A delay buffer for live channels, and account switching for channels relayed as HLS
- Names and synopses from TMDB in one language for every title
- Catalog and playback settings from the web panel, as users and accounts are now

## Tests

```sh
go test -race ./...
```

`internal/testkit` provides a fake Xtream panel that fails on purpose: silence in the middle of a file, dropped connections, trickling data, dead links and connection limits.

## License

[MIT](LICENSE)
