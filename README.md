<img src="logo.png" width="128">

# Sombrero
This is an SMB server integrated into the Sia decentralized cloud storage. Users can connect to it from their PCs and access the Sia storage like they would normally do with a regular remote drive.

## Prerequisites
* At least one `renterd` or `indexd` node running either locally or on a remote machine is required. The node needs to be funded, have the minimal required number of active storage contracts, and be accessible from the machine where the server is running.
Even though it is possible to use a single or multiple remote `renterd` nodes, it is recommended to run the node locally, to avoid an overhead caused by the additional Internet traffic.
How to set up a `renterd` node is described here: [https://github.com/SiaFoundation/renterd](https://github.com/SiaFoundation/renterd).
The setup process of an `indexd` node is described here: [https://github.com/SiaFoundation/indexd](https://github.com/SiaFoundation/indexd). Alternatively, one can connect to the [Sia Foundation indexer](https://sia.storage/).
* The SMB port 445 needs to be open on the machine where the server is running.

## Installing on Ubuntu
On Ubuntu, the installer script does the whole setup: it installs the server, sets PostgreSQL up in the Normal mode, writes the configuration, and runs the server as a systemd service under a user of its own.
```Bash
curl -fsSLO https://raw.githubusercontent.com/mike76-dev/sombrero/master/install-sombrero.sh
sudo bash install-sombrero.sh
```
It asks for the mode, whether to enable the [file API](#file-api) and [versioning](#previous-versions) in the Normal mode, and an API password, and prints how to reach the web UI when it is done. Where ufw is installed, it also asks whether to open port 445 to the local network or to everyone, and enables the firewall first, with SSH allowed, if it is not enabled yet; without ufw it points out that the port is reachable from everywhere. Run it again to upgrade the server to the latest release; the configuration and the data are kept. `sudo bash install-sombrero.sh --help` lists the options.

The released binaries need Ubuntu 26.04 / Debian 13 or newer. On an older system, use the Docker image or build from source.

The sections below describe the same setup by hand, which is also what to follow on the other systems.

## Installing PostgreSQL
This section will assume you are running Ubuntu Server 26.04. On the other systems, the commands may be different.

The default Ubuntu repositories ship an older PostgreSQL version, so add the official PostgreSQL (PGDG) repository first:
```Bash
sudo apt install postgresql-common -y
sudo /usr/share/postgresql-common/pgdg/apt.postgresql.org.sh -y
```
Then install PostgreSQL 18:
```Bash
sudo apt install postgresql-18 postgresql-contrib -y
```
Verify the installation:
```Bash
sudo systemctl status postgresql
```
You should see something like:
```
● postgresql.service - PostgreSQL RDBMS
     Loaded: loaded (/lib/systemd/system/postgresql.service; enabled)
     Active: active (exited)
```
If it is inactive, start and enable it:
```Bash
sudo systemctl enable --now postgresql
```
PostgreSQL creates a Unix user named postgres. Switch to it:
```Bash
sudo -i -u postgres
```
Then open the PostgreSQL shell:
```Bash
psql
```
You should see something like:
```
psql (18.x)
Type "help" for help.

postgres=#
```
Inside the `psql` prompt:
```SQL
CREATE DATABASE <DATABASE>;
CREATE USER <USER> WITH ENCRYPTED PASSWORD '<DB_PASSWORD>';
GRANT ALL PRIVILEGES ON DATABASE <DATABASE> TO <USER>;
\c <DATABASE>
GRANT USAGE ON SCHEMA public TO <USER>;
GRANT CREATE ON SCHEMA public TO <USER>;

```
Take a note of `<DATABASE>`, `<USER>`, and `<DB_PASSWORD>`, as you will need these values later on.
Exit `psql` with:
```SQL
\q
```

## Running the Server
A config file, `sombrero.yml`, needs to be created in the directory where the server will be running. It should contain the following lines:
```YAML
debug: false               # indicates whether to display the session ID and key for tools like Wireshark to decrypt the encrypted data,
                           # also enables or disables verbose logging
mode: normal               # the server mode: 'normal' or 'lite' (see below)
maxConnections: 30         # the maximum number of connections open at once from the same IP; one more gets the IP banned
maxConnectionRate: 300     # optional: connections accepted from the same IP within 10 minutes; one more gets the IP banned.
                           # Defaults to 300; a negative value turns the rule off
maxLoginFailures: 20       # optional: failed logins from the same IP within 10 minutes; one more gets the IP banned.
                           # Defaults to 20; a negative value turns the rule off
anonymous: false           # optional: whether clients presenting no credentials at all are admitted; a share
                           # has to offer it as well (see below). If omitted, they are turned away
api:
  address: 127.0.0.1:9999  # the address the API is listening on; defaults to localhost, since the API administers
                           # the whole server. Change it only if the API needs to be reached from another machine,
                           # and put a reverse proxy with TLS in front of it if you do
  password: <API_PASSWORD> # the password to access the API; the server refuses to start without one
database:
  host: 127.0.0.1          # the address of the PostgreSQL server
  port: 5432               # the port number of the PostgreSQL server
  user: <USER>             # the name of the database user from the previous section
  password: <DB_PASSWORD>  # the password of the database user from the previous section; should be at least 4 characters long
  database: <DATABASE>     # the name of the PostgreSQL database from the previous section
  sslMode: disable         # the SSL mode of the PostgreSQL server
indexd:
  appName: Sombrero                                                              # the name of the app, unique to the `indexd` node being connected to
  description: Sombrero SMB server                                               # description of the app
  logoURL: https://raw.githubusercontent.com/mike76-dev/sombrero/master/logo.png # URL of the app logo, can be left as it is
  serviceURL: https://github.com/mike76-dev/sombrero                             # URL of the app itself, can be left as it is (Sombrero has no service page)
  seedPhrase: ''                                                                 # if omitted, the server will generate a new seed phrase and put it here
  maxBufferAge: never                                                            # optional: how long the data that does not fill a slab may wait to be packed
                                                                                 # with the data of other files; if omitted, it waits indefinitely
  fragmentationThreshold: 0.25                                                   # optional: how much of a slab may be dead space before it is reported, as a fraction
                                                                                 # between 0 and 1; if omitted, defaults to 0.25
  fragmentationCheck: 1h                                                         # optional: how often to look for the dead space; 'never' turns the check off and leaves
                                                                                 # it to the web UI and the API to report on demand
  defragment: false                                                              # optional: whether the check also repacks the slabs it reports, instead of only reporting
                                                                                 # them; if omitted, nothing is repacked on its own
  maxBufferedData: 0                                                             # optional: the most data, in bytes, that all shares may keep in the database waiting
                                                                                 # to be uploaded before clients' writes are held back; if omitted, there is no limit
backup:                       # optional: catalogs of what the shares hold, to restore the server from without its database
  enabled: false              # off unless set; with backups on, leftover data is uploaded after 24h unless maxBufferAge says otherwise
  path: /var/backups/sombrero # optional: a folder on this machine for the catalogs; if omitted, only the copies on the network are kept.
                              # The catalogs hold the app keys, so treat the folder like the database
  interval: 15m               # optional: how often the local catalog is written; defaults to 15m
  networkInterval: 24h        # optional: how often a catalog is written into each share; 'never' turns that off; if omitted,
                              # follows maxBufferAge, or 24h if that is omitted too
  keep: 7                     # optional: how many catalogs to keep, per connection and per place; defaults to 7
  inlineCap: 262144           # optional: the largest piece of a file still waiting in the database that a catalog carries itself,
                              # in bytes, so that the file is complete in the backup; defaults to 262144
files:                        # optional: the file API, which lets the accounts reach their shares over HTTP (see below)
  enabled: false              # off unless set; needs the Normal mode
editor:                       # optional: edits documents in the browser with a Collabora Online server (see below); needs the file API
  collabora: https://office.example.com # the address of the Collabora Online server, as the browsers reach it
  url: https://files.example.com        # optional: the address of this server as Collabora reaches it; defaults to the address the browser used
versioning:                   # optional: keeps the previous contents of replaced files (see below)
  enabled: false              # off unless set; needs the Normal mode
  gap: 10m                    # optional: saves closer together than this belong to one editing session and leave one version; defaults to 10m, "never" keeps every single save
  maxSession: 1h              # optional: an editing session longer than this leaves a version at the next save; defaults to 1h, "never" leaves one per session
  maxVersions: 10             # optional: how many versions of a file are kept; defaults to 10
  maxAge: 720h                # optional: how long a version is kept; defaults to 720h (30 days), "never" keeps them forever
activity:                     # optional: the activity feed of the shares (see below)
  retention: 2160h            # optional: how long an entry is kept; defaults to 2160h (90 days), "never" keeps them forever
service:                      # optional: runs the server as a hosted service with renters, plans and invoices (see below)
  enabled: false              # off unless set; needs the Normal mode and an `indexd` share
```
The server can be started either as a standalone executable or as a service (the latter is preferred). For example, on Linux:
```Bash
sudo sombrero --dir=<PATH_TO_SOMBRERO.YML>
```
The superuser access is required because of the port 445 that the server is listening on.

Now, you need to register shares and add user accounts that will be accessing these shares.
This can be done either from the web UI, which is served at the API address under `/admin` (`http://127.0.0.1:9999/admin` by default), or with the API calls described below. The typical workflow is:

### 1. Create a workgroup
A workgroup can contain an arbitrary number of user accounts. Each workgroup can connect to a remote share and have its own storage quota on that share.
```Bash
curl -u "":<API_PASSWORD> -X POST "http://127.0.0.1:9999/api/workgroup"
```
or
```Bash
curl -u "":<API_PASSWORD> -X POST "http://127.0.0.1:9999/api/workgroup" -d '{"name":"home"}'
```
The difference between the two calls is that the second call allows creating a named workgroup.
This is only useful when you a running a private server and know for sure that no other workgroup with the same name will ever be created.

Example of the output:
```Bash
{"uuid":"8303eeb8-f30e-4607-9eb7-875df2c5bd52"}
```

### 2. Add user account(s) to the workgroup
```Bash
curl -u "":<API_PASSWORD> -X POST "http://127.0.0.1:9999/api/account" -d '{"username":"test","password":"123","workgroup":"8303eeb8-f30e-4607-9eb7-875df2c5bd52"}'
```
or
```Bash
curl -u "":<API_PASSWORD> -X POST "http://127.0.0.1:9999/api/account" -d '{"username":"test","password":"123","workgroup":"home"}'
```

### 3. Register a share
```Bash
curl -u "":<API_PASSWORD> -X POST "http://127.0.0.1:9999/api/share" -d '{"name":"shared-renterd","type":"renterd","serverName":"http://127.0.0.1:9980","password":"1234","bucket":"default","remark":"renterd"}'
```
or
```Bash
curl -u "":<API_PASSWORD> -X POST "http://127.0.0.1:9999/api/share" -d '{"name":"shared-indexd","type":"indexd","serverName":"https://sia.storage","remark":"Sia Foundation indexer","dataShards":10,"parityShards":20}'
```

### 4. Connect the workgroup to the share
Connecting takes a while — the client warms up a connection to every host, and an `indexd`
share waits for a person to approve the registration first — so the calls that start a
connection return right away and the connection is made in the background. `GET` reports how
far along it is: `awaiting-approval`, `registering` or `connecting` while it runs, and
`connected` or `failed` when it is over.

In case of a `renterd` share, simply call
```Bash
curl -u "":<API_PASSWORD> -X PUT "http://127.0.0.1:9999/api/connect/home/shared-renterd"
```
Connecting to an `indexd` share is slightly more involved. First, request a connection:
```Bash
curl -u "":<API_PASSWORD> -X POST "http://127.0.0.1:9999/api/connect/8303eeb8-f30e-4607-9eb7-875df2c5bd52/shared-indexd"
```
Example of the output:
```Bash
{"state":"awaiting-approval","started":"2026-09-08T10:15:04Z","since":"2026-09-08T10:15:04Z","url":"https://sia.storage/auth/connect/d10f2a960d7dfc947248f58758619b74"}
```
Visit the URL provided and accept the connection. That is all it takes: the server picks the
approval up and connects the share. Follow it with
```Bash
curl -u "":<API_PASSWORD> "http://127.0.0.1:9999/api/connect/8303eeb8-f30e-4607-9eb7-875df2c5bd52/shared-indexd"
```
Example of the output once it is done:
```Bash
{"state":"connected","started":"2026-09-08T10:15:04Z","since":"2026-09-08T10:15:41Z","appKey":"03a2aab52b79f674354af35b0030cd0cd45b51f53a1a75795a58c85844767b3d3ac38242c05637cac5b8b7fbcea55d29826845fdfc0ef19894d7640438f43a22"}
```
Keep that app key: it is what reconnects this workgroup to the share, and it is reported
once and never again.
```Bash
curl -u "":<API_PASSWORD> -X PUT "http://127.0.0.1:9999/api/connect/8303eeb8-f30e-4607-9eb7-875df2c5bd52/shared-indexd" -d '{"appKey":"03a2aab5..."}'
```
An indexer that issues pre-authorized keys offers a first connection without the approval
step. Obtain a key from the indexer and pass it instead of requesting a connection:
```Bash
curl -u "":<API_PASSWORD> -X PUT "http://127.0.0.1:9999/api/connect/8303eeb8-f30e-4607-9eb7-875df2c5bd52/shared-indexd" -d '{"preAuthorizedKey":"7f1c93e0..."}'
```
The connection starts in the `registering` phase and ends `connected`, with the new app key
reported once as above. The pre-authorized key only signs this one request; it is neither
stored nor reported, and a key that has expired or has been used up is refused by the
indexer, which the `failed` state reports.

### 5. Grant access to the share
To grant an account access to the share, run:
```Bash
curl -u "":<API_PASSWORD> -X PUT "http://127.0.0.1:9999/api/share/shared-indexd/policy?username=test&workgroup=8303eeb8-f30e-4607-9eb7-875df2c5bd52&read=true&write=true&delete=true&execute=true"
```

## Web UI
The server ships with a web UI in two parts, built into the binary and served at the API address, so there is nothing separate to run or deploy. The administration, under `/admin`, covers the same ground as the API: open `http://127.0.0.1:9999/admin` in a browser and enter `<API_PASSWORD>` on the Settings page. The library, at the root, is for the accounts: it lets them log in with the credentials they use for the shares and browse, download, upload and manage their files in the browser, previous versions, folder history and deleted files included, and it requires the [file API](#file-api) to be enabled. The pages, the setup wizard, and how to build the UI are described in [web/README.md](web/README.md). A server that runs as a [hosted service](#hosted-service) serves a third part, the renter area, under `/renter`.

## Running in Docker
The server can also run in a container. The image is published for `amd64` and `arm64` as `ghcr.io/mike76-dev/sombrero`, tagged with the version and with `latest`. It is the same for both modes, since the mode is read from `sombrero.yml` at startup, and it has the web UI built in. To build it from the source instead, run in the repository root:
```Bash
docker build -t ghcr.io/mike76-dev/sombrero .
```
The container runs on the host network, so the instructions below assume a Linux host. This way the server sees the real addresses of its clients, which the bans rely on, and offers them the host's network interfaces for multichannel rather than the container's. It also means the API listens wherever `api.address` says, exactly as without Docker: `127.0.0.1:9999` keeps it reachable from the host alone.

The data directory is mounted at `/data` in the container. Put `sombrero.yml` there before the first start. The server runs as root inside the container, so the files it creates there, such as `store.json`, belong to root.

### Running in the [Lite mode](#lite-mode)
With `mode: lite` in `data/sombrero.yml`, nothing else is needed:
```Bash
docker run -d --name sombrero --network host --restart unless-stopped --stop-timeout 60 -v ./data:/data ghcr.io/mike76-dev/sombrero
```
`--stop-timeout` gives the server time to finish the uploads in flight when the container is stopped. To upgrade, pull the new image and replace the container; the data directory stays as it is:
```Bash
docker pull ghcr.io/mike76-dev/sombrero
docker rm -f sombrero
```
and then run the `docker run` command above again.

### Running in the Normal mode
`compose.yaml` runs the server together with PostgreSQL, which listens on the host's `127.0.0.1` only. Create a `.env` file next to it with the database password, and the port if 5432 is already taken, e.g. by a PostgreSQL installed on the host:
```
SOMBRERO_DB_PASSWORD=<DB_PASSWORD>
SOMBRERO_DB_PORT=5432
```
The `database` section of `data/sombrero.yml` has to match:
```YAML
database:
  host: 127.0.0.1
  port: 5432               # SOMBRERO_DB_PORT
  user: sombrero
  password: <DB_PASSWORD>  # SOMBRERO_DB_PASSWORD
  database: sombrero
  sslMode: disable
```
Then start both containers:
```Bash
docker compose up -d
```
The database is kept in the `postgres` volume. To follow the server log, run `docker compose logs -f sombrero`; to stop both containers, `docker compose down`. To upgrade:
```Bash
docker compose pull
docker compose up -d
```

## Upload Packing
A file whose size is not a multiple of the slab size leaves a piece of data behind that is too small for a slab of its own. Such pieces are kept in the database until they can be packed together into a full slab, which is uploaded as one. By default they are kept for as long as that takes, because an incomplete slab occupies as much storage as a full one. Setting `maxBufferAge` (for example, `24h`) uploads them regardless once they have waited that long, however little has accumulated by then.

## Upload Backlog
What clients write to an `indexd` share is stored in the database first and uploaded to the network in the background. If clients write faster than the network takes the data, the backlog grows until the database runs out of disk space. Setting `maxBufferedData` caps the backlog across all shares:

- Once half of it is used, clients are no longer allowed more writes in flight than they already have, so they stop speeding up.
- At the limit, writes wait for the backlog to drain, which is what holds the client back: it is left waiting for the answers it needs before it can send more. A write that waits for more than 5 minutes fails: the client reports that the disk is full, and the file being written is not stored.
- While the backlog is at the limit, the leftover pieces waiting to be packed are uploaded straight away, even if they don't fill a slab, as though `maxBufferAge` had passed.

Uploading frees the data in the database, but PostgreSQL reclaims the disk space only when it vacuums the table. Even then the table keeps its largest size and reuses the space instead of returning it. The disk the database uses therefore grows to about `maxBufferedData` plus whatever the vacuum has not reclaimed yet, so set it to about half the free space on that disk. The server logs a warning when the table takes more than twice `maxBufferedData` and at least 64 MiB more than the data it holds, which means the vacuum is falling behind.

The limit also has to be large enough for the clients. A client on a local network can write twenty times faster than the Sia network takes the data, and the limit is what covers the difference: a gigabyte of it holds about half a minute of one fast copy. Set it too low and copies fail with a full disk instead of slowing down.

The web UI reports both figures on its Statistics page, across all shares: how much is waiting to be uploaded right now, and how much database space the buffers occupy. The second one grows to the largest backlog the server has ever held and stays there, even once everything has been uploaded, because the space is reused rather than given back.

The limit only applies to `indexd` shares, so it has no effect in the [Lite mode](#lite-mode). `renterd` keeps its own upload cache, which Sombrero cannot see.

## Monitoring
The server answers `GET /health` without a password, for a reverse proxy, an uptime monitor or a standby server to check it with. The answer is `{"status":"ok","version":"<VERSION>"}` with the status code 200 while the server runs and its store answers, and `{"status":"unavailable", ...}` with the status code 503 when the database does not answer within five seconds. The check is served at the API address, so behind a proxy it is `https://sombrero.example.com/health`:
```Bash
curl "http://127.0.0.1:9999/health"
```
`GET /api/metrics` returns the metrics of the server in the text format that Prometheus and the monitoring systems compatible with it scrape, behind the API password like the rest of the API. The metrics cover the server itself (`sombrero_info`, `sombrero_start_time_seconds`, `sombrero_store_up`, `sombrero_shares` by backend, `sombrero_connections`), SMB (`sombrero_smb_sessions`, `sombrero_smb_opens_total`, `sombrero_smb_password_errors_total`, `sombrero_smb_permission_errors_total`, `sombrero_smb_sent_bytes_total`, `sombrero_smb_received_bytes_total`), the [upload backlog](#upload-backlog) (`sombrero_backlog_bytes`, `sombrero_backlog_limit_bytes`, `sombrero_backlog_disk_bytes`), the transfers of each running connection to and from the network in bytes of file data, before the redundancy the network adds (`sombrero_network_uploaded_bytes_total` and `sombrero_network_downloaded_bytes_total` by share and workgroup, the workgroup empty on a `renterd` share), and the HTTP surfaces (`sombrero_http_requests_total` and the histogram `sombrero_http_request_duration_seconds`, each by handler: `api`, `files`, `dav` and `web`). A scrape job names the path and the password:
```YAML
scrape_configs:
  - job_name: sombrero
    metrics_path: /api/metrics
    basic_auth:
      username: ""
      password: <API_PASSWORD>
    static_configs:
      - targets: ["127.0.0.1:9999"]
```

## Slab Fragmentation
Deleting or overwriting a file punches a hole in the slab it was packed into, and an upload that `maxBufferAge` sent off before the slab was full leaves the rest of it empty. Either way, the share keeps paying for the whole slab, so both count as dead space. A slab belongs to the workgroup that uploaded it, so each workgroup's connection to the share looks for it in its own slabs every `fragmentationCheck` (`1h` by default, `never` to turn the check off) and reports the slabs that are at least `fragmentationThreshold` dead space (`0.25` by default).

Setting `defragment: true` has the check repack what it reports instead of only reporting it: what is still referenced in those slabs is downloaded, put back into the upload queue to be packed together with the data of other files, and the slabs it came out of are unpinned once nothing reads from them any more.

Repacking costs what any other upload of the same data costs, and between a round and the packed slab that follows it the moved data sits in the database rather than on the network. Rounds give way to what clients are writing: one only starts while less than a slab's worth of data is waiting to be uploaded, and `maxBufferAge` is what bounds how long the moved data waits there.

## Slab Metadata
An `indexd` account knows its slabs, but it doesn't know their file names. To make an account recoverable on its own, Sombrero writes the file names and offsets into the metadata of every slab it uploads. The metadata is encrypted with the account's app key, and it is updated whenever a file is renamed, deleted, overwritten or defragmented. An import of such an account restores the files with their original names and paths, without the database (see [Import](web/README.md#import)).

There is one limitation: the indexer allows at most 1 KiB of metadata per slab, which is enough for about ten files. A slab that belongs to one large file, or to a handful of small ones, is described completely. A slab packed with many small files describes only the first ones and records how many were left out.

Slabs that cannot be matched to file names are imported as files in `/lost+found`, one file per slab, named after the slab. This happens to slabs uploaded before the metadata existed, to slabs uploaded by other software, and to the parts of a crowded slab that the metadata could not describe. The Import page can sort these files out to some extent; see [Lost and found](web/README.md#lost-and-found).

## Backups
The data of an `indexd` share is on the network, but the names of the files, the folders, the accounts and their rights are only in the database. If the database is lost, the slabs are still there and still paid for, but nothing says which file they belong to. Backups are there to close this gap.

A backup is a catalog: a small file that describes one share and one workgroup. It lists the accounts of the workgroup with their password hashes, who may do what on the share, the app key the connection was made with, and every folder and file, with the objects on the network that hold each file's data. The data itself is not copied anywhere, so a catalog is small even for a large share.

Backups are off by default. Turn them on in `sombrero.yml`:
```yaml
backup:
  enabled: true
  path: /var/backups/sombrero
```
The server then writes a catalog of every connection into that folder every 15 minutes, keeps the newest 7 of each, and writes one more file with what belongs to no connection: all shares, all workgroups with their accounts, and the bans. Once a day, or once per `maxBufferAge` if that is set, it also writes a catalog into each `indexd` share itself, as a file under `/.sombrero/catalog`, so that the account on the network carries a description of what it holds. This catalog is a file like any other: it waits in the database with the rest of the leftover data and reaches the network together with it. This is why it is not written more often than the leftover data is uploaded. If it were, it would be pruned before it ever got there. The catalog is encrypted with a key derived from the app key, and the folder belongs to the oldest account of the workgroup that has a password, so the other members of the workgroup do not see it, and nobody who logs in as a guest can touch it. A workgroup with only guest accounts gets no catalog in its share.

A share can be left out. Untick "Back up" in the share's settings on the Shares page, and the server writes no catalog into that share and lets its leftover data wait for a full slab as if backups were off. The catalogs it had already written into that share are removed, because a catalog that is no longer refreshed gets older every day, and a recovery from the network would restore the share as it was back then. The catalog on this machine is written regardless, since it costs nothing.

Turning backups off for the whole server is different: the server then stops looking at the catalogs altogether, and the ones already in the shares stay where they are. If you do not want a later recovery to use them, delete the `/.sombrero` folder from each share yourself. All of these settings have their own fields in the config, see the listing above.

Two things follow from turning backups on. First, a catalog can only point at data that is on the network, so the server starts uploading leftover data after 24 hours instead of waiting for a full slab, unless `maxBufferAge` says otherwise. Until then, a file whose tail is still in the database is marked incomplete in the catalog, except for small pieces, which the catalog carries itself. Second, the folder the catalogs go to is as sensitive as the database. It holds the app keys and the password hashes; treat it accordingly, and copy it to another machine, because a backup on the disk that fails with the database is no backup.

There are two ways back. If you have a catalog file, use the Backup page of the web UI to restore it: the server registers the share, creates the workgroup, its accounts and policies, connects to the indexer with the stored app key, and recreates the folders and files. Nothing is downloaded or uploaded. If the server has lost everything and you only have the app key, the same page can recover the share from the network: give it the indexer and the key, and it finds the newest catalog in the account, opens it, and restores from that. Files written after that catalog are not in it, and a file whose last piece was still waiting to be uploaded when the catalog was written comes back with a hole where that piece belongs. Import the same account into the restored share afterwards: it brings the newer files over and fills the holes. Both ways are described in [web/README.md](web/README.md#backup).

A restore brings back what the database lost, not what was deleted. When a file is deleted, the slabs that held only that file are unpinned right away, and a catalog can only point at data that is still in the account. A restore applied over a working share therefore brings back a file that was renamed or whose row went missing, but not one that was deleted, unless the file was small enough for its bytes to be carried inside the catalog. The server checks for this: before it recreates the files, it reads the account with the app key from the catalog, and a file whose data is no longer there is left out and listed in the result rather than created as an entry nobody can open.

Do that import before you look at the orphaned slabs of a restored share. Until then, every slab that was uploaded after the catalog looks like an orphan to the server, because no file in the restored database refers to it. They are not orphans, and unpinning them would throw the data away. The import gives them their files back, and only what is still listed after that is in fact unused.

## Shared Folders
It is possible to define a list of shared folder names for each workgroup. Files uploaded or moved to such folders are not only visible for those users who uploaded or moved them, but for all members of the workgroup. Only working on `indexd` shares.

To create such list, run:
```Bash
curl -u "":<API_PASSWORD> -X PUT "http://127.0.0.1:9999/api/workgroup/8303eeb8-f30e-4607-9eb7-875df2c5bd52" -d '{"publicDirs":[{"path":"Public"},{"path":"Reports","readOnly":true,"caseSensitive":true}]}'
```
Every entry has the following fields:

| Field | Default | Description |
| --- | --- | --- |
| `path` | | The name of the shared folder. |
| `readOnly` | `false` | If `true`, a file in the folder may only be overwritten, renamed over, or deleted by the account that placed it there. The other members of the workgroup can only read it. If `false`, any member of the workgroup may rewrite or delete any file in the folder. |
| `caseSensitive` | `false` | If `true`, a folder is only shared when its name matches `path` exactly. |

The call replaces the whole list, so passing an empty list removes all shared folders of the workgroup. If the same folder name appears in the list more than once, only the first entry is kept.

Changing the list also applies to the folders that already exist: a folder whose name starts matching an entry becomes shared, a folder that no longer matches any entry becomes private again, and a folder that stays matched picks up the new flags.

## Granting Folders to Other Workgroups
Shared folders stay within one workgroup. To let the accounts of another workgroup into a folder, grant it to them. A grant names a folder of an `indexd` share, the workgroup it is granted to, and one of four levels:

| Level | What the accounts of the granted workgroup may do in the folder |
| --- | --- |
| `read` | See the folder and read its files. |
| `write` | Also add files and folders, and overwrite, rename and delete their own. |
| `delete` | Also overwrite, rename and delete the files and folders of others. |
| `admin` | The same as `delete` on the share; the level is reserved for managing the grant itself. |

The workgroup has to be connected to the share before a folder can be granted to it. A grant covers the whole subtree under its folder, and where several grants apply to a path, the highest level wins. Whatever a granted account puts into the folder stays visible to, and deletable by, the owner of the folder. A read-only shared folder keeps protecting its files whatever the level: only the account that placed a file there may change it.

A grant widens where the accounts may act, not what they may do. Each account still works within its policy on the share, so an account whose policy has no write permission cannot write into a granted folder either, whatever the level.

To grant a folder, run:
```Bash
curl -u "":<API_PASSWORD> -X PUT "http://127.0.0.1:9999/api/share/shared-indexd/grant?path=/Projects&workgroup=<WORKGROUP>&level=write"
```
where `<WORKGROUP>` is the UUID or the name of the workgroup. Running the call again with another level changes the grant in place. To revoke it, run:
```Bash
curl -u "":<API_PASSWORD> -X DELETE "http://127.0.0.1:9999/api/share/shared-indexd/grant?path=/Projects&workgroup=<WORKGROUP>"
```
`GET /api/share/<SHARE>/grants` lists the grants of a share (add `?path=` for one folder), and `GET /api/workgroup/<WORKGROUP>/grants` lists the folders granted to a workgroup. All of this is also available in the web UI: on the Shares page under each share, and on the Workgroups page.

The grants are what the clients see in the security descriptors of the files: the owner of a file and each granted workgroup appear as entries in the Security tab of Windows Explorer, with access matching the level. The identities are the server's own and do not resolve to names, and the descriptors cannot be edited from there; grants are managed through the API or the web UI.

## File API
The file API provides HTTP access to the shares for programs and web applications. The accounts are the same as for SMB, with the same passwords and the same rights, including the [granted folders](#granting-folders-to-other-workgroups). The file API is disabled unless it is enabled in the config file:
```YAML
files:
  enabled: true
```
It requires the Normal mode and is served at the API address under `/files`, alongside the web UI. Unlike the API, it is not protected by the API password. Instead, each call carries the session of an account. A session is started by logging in with the workgroup (by name or UUID), the username and the password:
```Bash
curl -c cookies.txt -X POST "http://127.0.0.1:9999/files/login" -d '{"workgroup":"<WORKGROUP>","username":"<USERNAME>","password":"<PASSWORD>"}'
```
The response identifies the account and its workgroup, and the session is returned in a cookie that is valid for 24 hours. `GET /files/me` returns the same information while the session is valid, and `POST /files/logout` terminates the session:
```Bash
curl -b cookies.txt "http://127.0.0.1:9999/files/me"
curl -b cookies.txt -X POST "http://127.0.0.1:9999/files/logout"
```
A logged-in account sees exactly what it would see over SMB. `GET /files/shares` lists the shares that the account's policies grant access to, with the read, write, delete and execute rights of the account on each; a guest account sees only the shares that allow guest access. `GET /files/share/<SHARE>/list?path=/Projects` lists a folder (the root of the share if no path is given) with the name, size and timestamps of every file and folder visible to the account, including the [granted folders](#granting-folders-to-other-workgroups). The listing also states whether the account may write and delete in the folder: the rights of the share policy, narrowed by the grant level in a folder of another workgroup. A client reads them again on entering a subfolder, because a folder may be granted at a higher level than its parent. `GET /files/share/<SHARE>/search?q=report` finds the files and folders of the whole share whose names contain the text, irrespective of case, among those the account may list, as entries of the same shape, by path and up to 200 of them:
```Bash
curl -b cookies.txt "http://127.0.0.1:9999/files/shares"
curl -b cookies.txt "http://127.0.0.1:9999/files/share/<SHARE>/list?path=/Projects"
curl -b cookies.txt "http://127.0.0.1:9999/files/share/<SHARE>/search?q=report"
```
`GET /files/share/<SHARE>/file?path=/Projects/plan.pdf` downloads a file. The file is sent as an attachment unless `inline=1` is added, in which case a browser displays it if it is able to. Images, audio, video and PDF documents are displayed as they are; a file of any other kind is displayed in a sandbox, so that a page uploaded to a share cannot execute scripts in the context of the server. Range requests are supported, so that a viewer can seek in a video or a PDF without downloading the entire file. A `HEAD` request to the same address returns the headers alone. Names containing special characters, such as spaces or brackets, must be URL-encoded in the query:
```Bash
curl -b cookies.txt -o plan.pdf "http://127.0.0.1:9999/files/share/<SHARE>/file?path=/Projects/plan.pdf"
```
`GET /files/share/<SHARE>/thumbnail?path=/Photos/garden.jpg` returns a small image of a JPEG, PNG, GIF, WebP, BMP or TIFF file, at most 256 pixels on its longer side, as a JPEG for a JPEG, turned upright according to its EXIF orientation, and as a PNG otherwise, so that transparency is kept. The thumbnail is made on the first request, which reads the file from the network, and kept in the `thumbnails` folder of the data directory, under a name derived from the file, until the file changes or nobody has asked for it for sixty days; a file above 64 MB, above 50 megapixels or not decodable has none, which is remembered as well. The response carries an `ETag`, and a request with `If-None-Match` is answered with `304 Not Modified` while the file is unchanged. A file of any other kind is answered with `404`:
```Bash
curl -b cookies.txt -o garden-small.jpg "http://127.0.0.1:9999/files/share/<SHARE>/thumbnail?path=/Photos/garden.jpg"
```
`GET /files/share/<SHARE>/archive?path=/Projects` downloads a folder as a zip archive named after it, with every file and folder under it that the account may list, empty folders included; the root of the share downloads the whole share, named after the share. Several `path` parameters, by `GET` or as a `POST` form for a selection too long for a query, download the files and folders named into one archive named after their folder. Files of a kind that is compressed already, such as images, videos and Office documents, are stored as they are. The archive is streamed as it is assembled, so its size is not announced in advance:
```Bash
curl -b cookies.txt -o Projects.zip "http://127.0.0.1:9999/files/share/<SHARE>/archive?path=/Projects"
curl -b cookies.txt -o Projects.zip -d "path=/Projects/plan.pdf" -d "path=/Projects/2026" "http://127.0.0.1:9999/files/share/<SHARE>/archive"
```
`PUT` to the same address stores the request body as the file at that path, replacing an existing file, and returns the name, size and timestamps of the new file. The body is transferred to the share in parts, so the file size is not limited. An empty body is rejected, because the network cannot store an empty file:
```Bash
curl -b cookies.txt -X PUT --data-binary @plan.pdf "http://127.0.0.1:9999/files/share/<SHARE>/file?path=/Projects/plan.pdf"
```
The remaining calls manage folders and names. `POST /files/share/<SHARE>/folder?path=/Projects/2026` creates a folder. `DELETE` on `.../file` or `.../folder` with a path removes a file or a folder; a folder that is not empty is removed only if `recursive=1` is added, and on a share that retains versions a file is removed together with its versions, and a folder together with the versions of the files under it, only if `purge=1` is added (see [Previous Versions](#previous-versions)). `POST /files/share/<SHARE>/rename?path=/Projects/plan.pdf&to=/Archive/plan.pdf` moves or renames a file or a folder; an existing destination is replaced only if `replace=1` is added. These calls are subject to the rights of the account at the respective path, in the same way as over SMB: creating or moving an item into a folder requires write access to that folder, deleting or moving an item requires the right to delete it, and the files of other accounts in a read-only folder remain protected:
```Bash
curl -b cookies.txt -X POST "http://127.0.0.1:9999/files/share/<SHARE>/folder?path=/Projects/2026"
curl -b cookies.txt -X DELETE "http://127.0.0.1:9999/files/share/<SHARE>/file?path=/Projects/plan.pdf"
curl -b cookies.txt -X DELETE "http://127.0.0.1:9999/files/share/<SHARE>/file?path=/Projects/plan.pdf&purge=1"
curl -b cookies.txt -X DELETE "http://127.0.0.1:9999/files/share/<SHARE>/folder?path=/Projects/2026&recursive=1"
curl -b cookies.txt -X POST "http://127.0.0.1:9999/files/share/<SHARE>/rename?path=/Projects/plan.pdf&to=/Archive/plan.pdf"
```

Failed logins from the same host are throttled in the same way as for the API. Reaching the file API from another machine is subject to the same recommendations as reaching the API: use an SSH tunnel or a reverse proxy with TLS (see [Running Behind a Reverse Proxy](#running-behind-a-reverse-proxy)), because the session cookie is otherwise transmitted in plain text.

## Previous Versions
The server is able to retain the previous contents of a file when the file is replaced, so that an earlier state may be examined or restored after an undesired change. Versioning is disabled unless it is enabled in the config file:
```YAML
versioning:
  enabled: true
  gap: 10m
  maxSession: 1h
  maxVersions: 10
  maxAge: 720h
```
Versioning requires the Normal mode and applies to `indexd` and `renterd` shares alike; in the Lite mode no versions are retained. A version is created whenever the contents of an existing file are replaced: when the file is written over SMB or uploaded through the file API, and when another file is renamed or moved over it, which is the manner in which most editors save a document. Some editors, Microsoft Word among them, save by renaming the file away to a temporary name, renaming the new file into its place and deleting the old one; the server recognises this sequence, provided that the old file is deleted within five minutes of being renamed away, and treats the deletion as the replacement. The previous contents are retained as a version, together with the time of the replacement and the account that performed it. On an `indexd` share, a version does not consume additional storage on the network, apart from the parts of the file that were changed by the replacement, because the slabs are shared between the file and its versions. On a `renterd` share, the previous contents are moved into the `.sombrero/versions` folder of the bucket as an object of their own, and the records of the versions are kept in the database; a version therefore occupies the full size of the file, and the folder must not be deleted or modified through `renterd` directly. Over SMB and through the file API the folder is not visible, and nothing can be created, written, renamed or deleted in it.

The scratch files of editors leave no versions at all, replaced or deleted: the swap and backup files of vim (`.name.swp`, `name~`), the lock files of Microsoft Office (`~$name`) and LibreOffice (`.~lock.name#`), the lock and autosave files of Emacs (`.#name`, `#name#`), and any file with the extension `.tmp`. A file that already has versions is retained whatever its name, so a document renamed to such a name keeps its history. Not every replacement produces a version, as an editor that saves automatically would otherwise produce a version every few minutes. Consecutive replacements performed by the same account are considered one editing session for as long as the interval between them does not exceed `gap`, and a session produces a single version, namely the contents the file had before the session began. A session that has exceeded `maxSession` in duration is concluded by the next replacement, which produces a version of its own. Setting either parameter to `never` disables the respective rule: `gap: never` retains a version of every replacement, and `maxSession: never` imposes no limit on the duration of a session. A replacement performed by a different account always concludes the session. When the number of versions of a file exceeds `maxVersions`, the oldest versions are removed. A version older than `maxAge` is removed by a job that runs once an hour. Setting either parameter to `never` disables the respective limit. An individual version may be exempted from both limits by marking it as kept through the file API; a kept version is neither counted towards `maxVersions` nor removed by `maxAge`, and remains until it is released or deleted explicitly.

The versions accompany the file: they are moved with it when it is renamed or moved. A deleted file is retained as a version of itself, alongside its earlier versions; they remain accessible at their `@GMT-` paths and through the file API until they are removed by `maxVersions` or `maxAge`, or explicitly through the API, and the storage of the file is released only then. A file is deleted together with its versions by adding `purge=1` to the `DELETE` call of the file API. The versions outlive their folder: an SMB client deletes the files of a folder before the folder itself, and the file API deletes them one by one when a folder is removed recursively, so each file is retained as a version, and a folder is deleted together with the versions of the files under it only by adding `purge=1`. A file of a deleted folder is restored through the file API once the folder has been created anew; the history of the deleted folder itself is not retained. An empty file is never stored on the network and has no versions. Restoring a version replaces the current contents of the file with those of the version; the replaced contents are retained as a version, irrespective of any editing session under way, so that a restoration may in turn be reverted. The exception is a file that holds a restored version and has not been modified since: its contents are retained already, and successive restorations therefore do not accumulate versions.

Folders have previous versions as well. A folder may be viewed as it was at any time at which a version of a file within it, at any depth, was last modified. The folder then lists the subfolders that existed at the time, and the files that existed at the time with the contents they held, the files deleted since included. A file whose contents at the time were not retained, for instance a file saved repeatedly within an editing session, is shown with the earliest retained contents that followed. A file renamed or moved since appears under its current name.

Windows clients present the versions in the Previous Versions tab of the file properties in Windows Explorer, each with the date of its last modification, and allow them to be opened, copied or restored from there. The Previous Versions tab of a folder lists the times at which the folder has a previous state. Opening one displays the folder as it was at that time, from which individual files may be opened or copied; restoring one copies every file of that state over the current contents of the folder. The versions are also accessible at the `@GMT-YYYY.MM.DD-HH.MM.SS` paths defined by the SMB protocol, with the timestamp in UTC, for files and folders alike; this is the mechanism the Previous Versions tab relies upon. A version is read-only: it may be read, but neither written to nor deleted through its path, and nothing may be created in a folder as it was.

The [file API](#file-api) provides access to the versions as well. `GET /files/share/<SHARE>/versions?path=/Projects/plan.pdf` lists the versions of a file, newest first, each with its identifier, size, modification time, the time of its replacement, the account that performed the replacement and whether it is kept. `POST /files/share/<SHARE>/keep?path=/Projects/plan.pdf&id=<ID>` marks a version as kept, exempting it from the `maxVersions` and `maxAge` limits, and `DELETE` on the same call releases it; both require the right to write the file. `GET /files/share/<SHARE>/version?path=/Projects/plan.pdf&id=<ID>` downloads a version in the same manner as a file, including range requests and `inline=1`. `POST /files/share/<SHARE>/restore?path=/Projects/plan.pdf&id=<ID>` restores a version and returns the name, size and timestamps of the file; the call requires the right to write the file. `DELETE /files/share/<SHARE>/versions?path=/Projects/plan.pdf&id=<ID>` removes one version, or all versions of the file if `id` is omitted; both forms require the right to delete the file. The versions of a deleted file remain accessible through these calls under the path of the file, the files of a deleted folder included, and restoring one re-creates the file, together with the folders of its path that are gone. `GET /files/share/<SHARE>/deleted?path=/Projects` lists the deleted files under a folder, at any depth, the whole share without a path, newest deletion first, each with its path, the identifier of the version its deletion left, its size and modification time, and the time and the account of the deletion; the versions of a deleted file are purged with the `DELETE` call above. A file on a share that retains no versions, as in the Lite mode, is listed with an empty set of versions:
```Bash
curl -b cookies.txt "http://127.0.0.1:9999/files/share/<SHARE>/versions?path=/Projects/plan.pdf"
curl -b cookies.txt "http://127.0.0.1:9999/files/share/<SHARE>/deleted"
curl -b cookies.txt -o plan-old.pdf "http://127.0.0.1:9999/files/share/<SHARE>/version?path=/Projects/plan.pdf&id=<ID>"
curl -b cookies.txt -X POST "http://127.0.0.1:9999/files/share/<SHARE>/restore?path=/Projects/plan.pdf&id=<ID>"
curl -b cookies.txt -X POST "http://127.0.0.1:9999/files/share/<SHARE>/keep?path=/Projects/plan.pdf&id=<ID>"
curl -b cookies.txt -X DELETE "http://127.0.0.1:9999/files/share/<SHARE>/versions?path=/Projects/plan.pdf&id=<ID>"
```
The previous states of a folder are accessible through the file API as well. `GET /files/share/<SHARE>/snapshots?path=/Projects` lists the times at which a folder has a previous state, newest first, in RFC 3339 format and in UTC, as are all the times the file API returns; a share that retains no versions returns an empty list. `GET /files/share/<SHARE>/list?path=/Projects&at=<TIME>` lists the folder as it was at the time, in the form of the current listing but without the rights, as a previous state is read-only. `GET /files/share/<SHARE>/version?path=/Projects/plan.pdf&at=<TIME>` downloads the contents a file held at the time, and `POST /files/share/<SHARE>/restore?path=/Projects/plan.pdf&at=<TIME>` restores them; a file whose current contents were current at the time is returned unchanged. The time may be any of the times listed by the `snapshots` call, or any other time:
```Bash
curl -b cookies.txt "http://127.0.0.1:9999/files/share/<SHARE>/snapshots?path=/Projects"
curl -b cookies.txt "http://127.0.0.1:9999/files/share/<SHARE>/list?path=/Projects&at=2026-11-05T17:30:00Z"
curl -b cookies.txt -o plan-then.pdf "http://127.0.0.1:9999/files/share/<SHARE>/version?path=/Projects/plan.pdf&at=2026-11-05T17:30:00Z"
curl -b cookies.txt -X POST "http://127.0.0.1:9999/files/share/<SHARE>/restore?path=/Projects/plan.pdf&at=2026-11-05T17:30:00Z"
```

## Activity Feed
The server records what the accounts do on the shares, over SMB, the file API, WebDAV and the editor alike: a file uploaded or updated, deleted, renamed or moved, a folder created or deleted, and a version restored. The feed of a share is kept per workgroup: an account sees what the accounts of its own workgroup did on the share, and nothing of other workgroups. An entry is kept for the `retention` of the `activity` section of the config file, 90 days unless set, and `never` keeps the entries forever:
```YAML
activity:
  retention: 2160h
``` The scratch files of editors, such as the `~$` and `.tmp` files of Microsoft Office, leave no entries, and a scratch file renamed onto a document, which is how some editors save, is recorded as an update of the document. The saves of an editing session are one entry: a file written again by the same account within ten minutes of its last write appears once, with the time and the size of the latest write. The feed requires the Normal mode, as the Lite mode keeps none.

`GET /files/share/<SHARE>/activity` returns the newest 50 entries, each with its ID, time, account, action (`upload`, `update`, `delete`, `rename`, `mkdir`, `rmdir` or `restore`), path, the new path of a rename or a move as `target`, and the size of an uploaded or restored file. `limit` sets the number of entries, up to 200, and `before=<ID>` continues from the last entry of an earlier page:
```Bash
curl -c cookies.txt -X POST "http://127.0.0.1:9999/files/login" -d '{"workgroup":"<WORKGROUP>","username":"<USERNAME>","password":"<PASSWORD>"}'
curl -b cookies.txt "http://127.0.0.1:9999/files/share/<SHARE>/activity?limit=100"
curl -b cookies.txt "http://127.0.0.1:9999/files/share/<SHARE>/activity?before=<ID>"
```

## Sharing Links
A file on a share can be given to somebody without an account through a sharing link. The link is an address with a token nobody guesses, at which the file is read as the account that made the link, so it opens whatever the account may read and stops working when the account loses that right or is removed. A link lasts until it is deleted, or until the time it was given on creation, after which it is dropped. The links to a file are visible to the accounts of the workgroup that made them, and any of them may delete one. Sharing links require the Normal mode, as the Lite mode keeps none.

`POST /files/share/<SHARE>/link?path=/Projects/plan.pdf` makes a link, lasting unless the body names the expiry, and returns its token and address with the account and time of its creation. `GET /files/share/<SHARE>/links?path=/Projects/plan.pdf` lists the links to the file, and `DELETE /files/share/<SHARE>/link?token=<TOKEN>` deletes one. The address itself needs no login: `GET /files/link/<TOKEN>` returns the file, shown in the browser where it is able to, under the same sandbox as the file API's own downloads, or saved with `download=1`:
```Bash
curl -c cookies.txt -X POST "http://127.0.0.1:9999/files/login" -d '{"workgroup":"<WORKGROUP>","username":"<USERNAME>","password":"<PASSWORD>"}'
curl -b cookies.txt -X POST "http://127.0.0.1:9999/files/share/<SHARE>/link?path=/Projects/plan.pdf" -d '{"expiresAt":"2026-12-31T23:59:59Z"}'
curl -b cookies.txt "http://127.0.0.1:9999/files/share/<SHARE>/links?path=/Projects/plan.pdf"
curl -b cookies.txt -X DELETE "http://127.0.0.1:9999/files/share/<SHARE>/link?token=<TOKEN>"
curl -o plan.pdf "http://127.0.0.1:9999/files/link/<TOKEN>?download=1"
```
The address a link carries is built from the request that made it, or from the `url` of the `editor` section of the config file where it is set, so behind a [reverse proxy](#running-behind-a-reverse-proxy) the public address is used.

## Editing Documents in the Browser
Documents on the shares can be edited in the browser with [Collabora Online](https://www.collaboraonline.com/), which is LibreOffice as a web service. Sombrero speaks the WOPI protocol to it: the editor fetches the document from the file API, the browsers edit it in the editor's own pages, and every save comes back to the file API as a replacement of the file, which versioning retains under the usual session rule. Several accounts editing one document work on it together, in one editing session. The feature requires the [file API](#file-api) and is enabled by naming the Collabora Online server in the config file:
```YAML
editor:
  collabora: https://office.example.com
  url: https://files.example.com
```
`collabora` is the address of the editor as the browsers reach it; `url` is the address of this server as the editor reaches it, which may be omitted where it is the address the browsers use, as it is behind a reverse proxy that serves both. The two must be able to reach each other: the editor calls the file API, and the browsers call both. In production both run behind TLS; on a single machine the editor may run without it:
```Bash
docker run -d --name collabora --restart unless-stopped --network host \
  -e "aliasgroup1=https://files.example.com:443" \
  -e "extra_params=--o:ssl.enable=false --o:ssl.termination=true" \
  collabora/code
```
`aliasgroup1` names the address of this server as the editor is allowed to call it, which must match `url`, or the address the browsers use, exactly; without it the editor refuses the document. The editor listens on port 9980 and is proxied like the web UI (see [Running Behind a Reverse Proxy](#running-behind-a-reverse-proxy)); the `collabora/code` image is the Collabora Online Development Edition, which is free to run under the Mozilla Public License and enforces no limit on users or documents; Collabora describes it as meant for testing, home use and small teams, and sells supported builds of the same software for larger deployments. OnlyOffice speaks WOPI as well, but has not been tested.

The library offers **Edit** on the documents the editor opens, which are those the editor's discovery document lists: the OpenDocument and Microsoft Office formats, RTF, Markdown and plain text among them. An account that may not write the file views it in the editor instead. The file API serves the editor at `GET /files/share/<SHARE>/edit?path=/Projects/plan.docx`, which issues an access token on the file and returns the editor's URL with the file named in it, and under `/files/wopi/`, where the editor reads the file, saves it and takes its lock with the token rather than a session. The token is good for as long as the session that issued it. A save over a file that changed in the meantime, over SMB for instance, is refused, and the editor asks the user whether to overwrite the file or to keep both; a lock held by another editor refuses the save as well.

## WebDAV
With the [file API](#file-api) enabled, the server also serves the shares over WebDAV at `/dav`, for the operating systems and the applications that mount a drive over HTTP. SMB is the protocol for a local network; WebDAV runs over HTTPS on port 443 behind the [reverse proxy](#running-behind-a-reverse-proxy), which is what lets a share be mounted across the internet without opening port 445 or setting up a VPN. The accounts and the rights are those of SMB, and the credentials are sent as HTTP Basic authentication, so WebDAV must only be reached over TLS. The root of `/dav` lists the shares the account may read, each as a folder, and the paths below it are the paths on the share. The username carries the workgroup, as the SMB login does: `<WORKGROUP>\<USERNAME>`, `<WORKGROUP>/<USERNAME>` or `<USERNAME>@<WORKGROUP>`, with the workgroup by name or UUID. Files are downloaded, including by range, and uploaded whole, folders are created, and both are renamed, moved, copied and deleted, each under the rights of the account at the path; a deleted file is kept as a version where the share retains them, as over SMB. Locks are kept for the editors that take one before writing. An empty file is not stored, as it is not over SMB, and a file is written in one piece, so an application that edits a file in place rather than saving it whole does not work over WebDAV.

Downloads over WebDAV and the [file API](#file-api) are served through a read cache shared between requests, which fetches the next piece of a file from the network while the current one is being sent, so a browser or a media player streams a file at the rate the network delivers it, and a request for a part of a file lately read is answered from memory. The cache holds up to 128 MB. A player that requests every sample of a file separately, as GNOME Videos does over a mounted WebDAV drive, opens hundreds of connections a second and does not play from any WebDAV server; players that keep a read buffer of their own, such as VLC and mpv, are made for streams of that kind.

The address to mount is `https://sombrero.example.com/dav/`, or `https://sombrero.example.com/dav/<SHARE>/` for one share. On macOS it goes into `Go -> Connect to Server...` of the Finder; on Linux into the file manager as `davs://sombrero.example.com/dav/`, or `davfs2` mounts it; on Windows into `Map network drive` with `Connect using different credentials`, where the built-in client requires HTTPS for Basic authentication and treats files larger than 50 MB as absent until the registry value `HKLM\SYSTEM\CurrentControlSet\Services\WebClient\Parameters\FileSizeLimitInBytes` is raised. Third-party clients such as Cyberduck, Mountain Duck or rclone avoid the limits of the built-in ones.

The [library](web/README.md) offers **Open in desktop application** on a document, which hands it to the office suite over WebDAV without mounting a drive: the suite opens the document from its WebDAV address, locks it while it is open and saves it to the share, and each save is retained as a version where the share keeps them. The link uses the Office URI schemes, so it works wherever an office suite is registered for them: Microsoft Office registers them, and LibreOffice does so on Linux and, when its installer is told to handle Microsoft Office documents, on Windows. The suite asks for the WebDAV credentials, and Microsoft Office sends them over HTTPS only.

## Guest and Anonymous Access
A share is reached only by the accounts its policies name, unless it is told to offer one of the two ways in below. Those are two different concepts, and both are turned off by default.

A **guest** is an account of a workgroup that has no password, so anybody who knows its name may log in as it. In every other way it is an ordinary account: it belongs to a workgroup, the policies of the share decide what it may do, and the files it uploads belong to it. Create one by leaving the password empty:
```Bash
curl -u "":<API_PASSWORD> -X POST "http://127.0.0.1:9999/api/account" -d '{"username":"guest","password":"","workgroup":"8303eeb8-f30e-4607-9eb7-875df2c5bd52"}'
```
Such an account is refused while no share offers guest access, since it would have nowhere to connect. A share offers it from its details with:
```Bash
curl -u "":<API_PASSWORD> -X PUT "http://127.0.0.1:9999/api/share/<SHARE_NAME>" -d '{"allowGuest":true}'
```

An **anonymous** client presents no credentials at all. This is turned off for the whole server unless `anonymous: true` is set in the config file. A share then offers it together with the folder to confine it to:
```Bash
curl -u "":<API_PASSWORD> -X PUT "http://127.0.0.1:9999/api/share/<SHARE_NAME>" -d '{"allowAnonymous":true,"publicDir":"public"}'
```
An anonymous session reaches that folder and nothing else: what it calls the root of the share is the folder itself, so the rest of the share has no name it could ask for. What it drops there every member of the share can see, while what they keep elsewhere stays as private from it as it is from each other. Everything in the folder belongs to one identity, so one anonymous client may delete what another dropped; the folder is public in both directions.

On an `indexd` share the folder is served by a connection of its own, made once under the reserved workgroup `00000000-0000-0000-0000-000000000000`:
```Bash
curl -u "":<API_PASSWORD> -X POST "http://127.0.0.1:9999/api/connect/00000000-0000-0000-0000-000000000000/<SHARE_NAME>"
```
The call returns a URL to approve, exactly as for any other workgroup. What anonymous uploads is then pinned under an app account of its own, with its own quota, so no workgroup pays for it. The server makes the folder itself; if a folder of that name is already there and belongs to somebody else, the share turns anonymous sessions away and says so in the log rather than handing that folder to everyone.

## Hosted Service
The server can be run as a storage service for other people. In that mode, the operator offers plans with a storage capacity and a price per month, and renters sign up for one, pay by the month and manage their own workgroups and members in a renter area served under `/renter`. All renters share one `indexd` share of the operator's indexer; every renter gets an app account of their own there, with the plan's capacity as its quota, so the renters' data are kept apart and each renter pays for what they store. The operator's workgroups and shares are unaffected and continue to work as described above.

The service needs the Normal mode, the administration API of the `indexd` node, and a mail server for the messages to the renters. It is turned on and configured by the `service` section of the config file:
```YAML
service:
  enabled: true
  publicURL: https://storage.example.com # the address under which the renters reach this server; the links in the mails and the return
                                         # from the payment page use it, so it is required for the signup and for online payments
  share: shared                          # the `indexd` share the renters' workgroups are connected to
  termsVersion: 2027-01                  # optional: the version of the terms of service a signup accepts, printed on the invoices
  terms: terms.html                      # optional: the terms of service as an HTML fragment, shown in the renter area;
                                         # relative to the directory of the config file unless absolute
  signup: true                           # optional: lets visitors sign up; if omitted, renters are created by the operator only
  indexdAdmin:
    address: http://127.0.0.1:9970       # the address of the `indexd` API
    password: <INDEXD_ADMIN_PASSWORD>    # the admin password of `indexd`, for the app accounts and the quotas
  mail:                                  # the SMTP account the service sends from; TLS from the start on port 465, STARTTLS on any other
    host: smtp.example.net
    port: 465
    user: service@example.com
    password: <MAILBOX_PASSWORD>
    from: service@example.com
  billing:
    currency: EUR                        # the ISO 4217 code of the currency the plans are priced and the invoices issued in
    leadTime: 168h                       # optional: how long before a period its invoice is issued; defaults to 168h (7 days)
    grace: 168h                          # optional: how long an overdue renter keeps full access; defaults to 168h (7 days)
    restriction: 336h                    # optional: how long after that the renter may read but not write; defaults to 336h (14 days)
    retention: 1440h                     # optional: how long a suspended renter's data are kept; defaults to 1440h (60 days)
    issuer: |                            # the operator's name, address and tax identifiers, printed on the invoices line by line
      Example Storage
      Musterstraße 1
      12345 Musterstadt
      VAT ID DE123456789
    tax:                                 # the tax rule the invoices follow (see below)
      home: DE
      rates:
        DE: 19
      otherRate: 0
      otherNote: Not subject to tax in the country of the provider.
      businessArea: [AT, BE, FR]
      businessNote: Reverse charge. The recipient is liable for the tax.
  wallet:                                # optional: payments in Siacoin, received through a `walletd` node (see below)
    address: http://127.0.0.1:9984
    password: <WALLETD_PASSWORD>
    walletID: "1"                        # the watch-only wallet at `walletd` the deposit addresses are added to
    seed: <RECOVERY_PHRASE>              # the recovery phrase the deposit addresses are derived from
    unlockConfirmations: 1               # optional: confirmations after which a payment counts; defaults to 1
    finalConfirmations: 6                # optional: confirmations after which it is final; defaults to 6
    rateStaleAfter: 1h                   # optional: how old the exchange rate may be to quote at; defaults to 1h
    quoteWindow: 30m                     # optional: how long a quoted amount is valid; defaults to 30m
    tolerance: 1                         # optional: how many percent short of the quote a payment may be and still settle; defaults to 1
  stripe:                                # optional: online payments through Stripe (see below)
    secretKey: <SECRET_KEY>              # a secret key with write access to Customers, Checkout Sessions, PaymentIntents and PaymentMethods
    webhookSecret: <WEBHOOK_SECRET>      # the signing secret of the webhook endpoint
```

### Plans and renters
The plans are edited on the Plans page of the administration: each has a key, a name, a capacity, a monthly price, and the number of workgroups and of members per workgroup it allows. A plan that is not active is kept for the renters who are on it, but is not offered to new ones.

A renter is either created by the operator on the Renters page, or signs up on their own at `/renter/signup` when `signup` is set. A signup asks for an e-mail address, a password, a handle, the plan, the billing details, and the acceptance of the terms; the address is verified by a link sent to it, after which the first invoice is issued. The renter becomes active when it is paid, and the service then creates the app account at the `indexd` node, applies the plan's quota, and lets the renter create their workgroups and members in the renter area. Those are ordinary workgroups and accounts of this server, connected to the renters' share with the renter's key, so they log in to the library and connect to the share like any other account.

In the renter area, a renter sees the plan, the storage used, the invoices with their documents, the workgroups and their members, and may change the plan. A change to a larger plan takes effect at once and is invoiced for the days left of the current period; a change to a smaller one takes effect when the next period starts, provided that the data and the workgroups fit.

### Invoices and payment
Invoices are issued monthly in advance, `leadTime` before the period starts, and are due on the period's first day; the first one at signup is due `leadTime` after it is issued. Every invoice is numbered by year, rendered as a PDF once at issue, and sent to the renter by mail with the link to its page. The tax follows the `tax` rule: a renter in the `home` country pays the rate given for it under `rates`, as does a renter in any other country listed there; a business renter with a tax ID in a country of the `businessArea` other than `home` pays no tax and is told why by `businessNote`; a renter in a country without a rate pays `otherRate` with `otherNote`, or the home rate where `otherRate` is not set. An operator who charges no tax at all sets `exempt: true` and the sentence to print as `exemptNote`. The rates are percentages; the amounts are kept in the smallest unit of the currency.

An unpaid invoice moves the renter along a ladder: full access for `grace` after the due date, then reading only for `restriction`, then no access at all. A suspended renter whose data have been kept for `retention` is reported in the log for the operator to close. Payment at any step restores the access. The billing runs every hour.

A renter pays an invoice in one of two ways, or the operator marks it paid by hand on the Renters page:

- **Online, through Stripe.** The renter is sent to Stripe's payment page for the amount, with whatever payment methods the Stripe account offers, and the method used is kept for the invoices to come, which are charged without the renter's doing. The stored method is named on the renter's overview and can be removed there. A charge that fails is told to the renter by mail with the link to pay by hand; a payment the bank confirms later, such as a direct debit, leaves the invoice marked as being processed until Stripe reports the result. Stripe calls back at `<publicURL>/renter/api/stripe/webhook`, so a webhook endpoint for the events `checkout.session.completed`, `payment_intent.succeeded`, `payment_intent.payment_failed` and `charge.refunded` has to be registered in the Stripe dashboard, and its signing secret put into the config file. Stripe is given the invoice number and the amount, and the renter's e-mail address, billing name and handle for the customer record, and nothing else. A refund made in the Stripe dashboard marks the invoice refunded here.
- **In Siacoin, through `walletd`.** The renter is quoted the amount in siacoins at the exchange rate of the `indexd` node's explorer, to a deposit address of their own that is derived from the `seed` and registered with the watch-only wallet `walletID` at `walletd`. The quote is valid for `quoteWindow`; a payment within `tolerance` percent of it settles the invoice at `unlockConfirmations`, and an amount above the invoice is credited to the renter, as is a payment that arrives late. The service only watches the wallet, every minute, and never spends from it; the operator sweeps the coins with the seed elsewhere. The wallet at `walletd` has to exist as a watch-only wallet before the first quote is made, and the password is the API password of `walletd`.

A credit on a renter's account is applied to their next invoices. The operator may adjust it on the Renters page, for example to record a payment received outside both ways.

### For the books
The Renters page exports the invoices of a month and the Siacoin payments received in it as CSV files. The invoice export has one row per invoice with the renter's handle, e-mail address, country and tax ID, the period, the plan, the amounts, the tax rate, the status, and how and when it was paid; the ledger export has one row per Siacoin output with its value, the rate it was valued at, the invoice it settled, and the part credited to the renter.

### The renter area
The renter area is served at the API address under `/renter`, next to the library and the administration, and needs the reverse proxy described below in the same way. Its pages are the signup, the login with the password reset, the overview with the plan, the storage, the payment method and the credit, the invoices with the payment options, the workgroups with their members, and the terms of service. The renter area and the library are two different logins: a renter logs in to the former with their e-mail address, the members of their workgroups log in to the latter with their account credentials.

## Lite Mode
If you only intend to connect to `renterd` shares, you can run the server in the Lite mode by setting `mode: lite` in the config file. In this mode, no PostgreSQL database is required: the shares, workgroups, accounts, access policies, and the ban list are kept in a JSON file (`store.json`) in the data directory, and the `database` and `indexd` sections of the config file may be omitted. `indexd` shares are not supported in the Lite mode.

## Security Considerations
An open TCP port 445 attracts thousands of attackers and those who look for a free storage. For this reason, guest and anonymous accesses are turned off by default. Even when the server is running on a private LAN, it should not be a problem to create a password-protected account like described above; a share that admits anybody is worth a deliberate decision, and [Guest and Anonymous Access](#guest-and-anonymous-access) describes what each of them can reach.

The API administers the whole server, so it listens on `127.0.0.1` unless the config file says otherwise, and the server refuses to start without an API password. Repeated failed logins from the same host are throttled. If you do need to reach the API or the web UI from another machine, prefer an SSH tunnel:
```Bash
ssh -N -L 9999:127.0.0.1:9999 <USER>@<SERVER_NET_ADDRESS>
```
Binding the API to a public interface exposes the password over plain HTTP; put a reverse proxy with TLS in front of it if you go that way, and see [Running Behind a Reverse Proxy](#running-behind-a-reverse-proxy) below.

The server also has a built-in abuse protection. A remote address is permanently banned when it holds more than `maxConnections` connections open at once, when it opens more than `maxConnectionRate` connections within 10 minutes, or when more than `maxLoginFailures` logins from it fail within 10 minutes. The first rule catches a client that floods the server, the second one that scans or reconnects in a loop, the third one that guesses passwords. Each limit is set in the config file (see above), and a negative value turns the rule off. Anonymous and guest logins refused because the server admits neither are not counted as failed logins, since many clients try one of them before asking the user for a password.

Also banned are those remote hosts, which continue sending SMB1 requests after receiving the initial SMB2 response from the server.

The bans are saved in the database, and the reason for the ban is provided. If a host ends up banned by mistake, it can be removed manually:
```Bash
curl -u "":<API_PASSWORD> -X DELETE "http://127.0.0.1:9999/api/ban/<IP_OF_THE_REMOTE_HOST>"
```

## Running Behind a Reverse Proxy
The API and the web UI are served over plain HTTP, so reaching them from another machine calls for a reverse proxy that terminates TLS. The proxy has to run on the same machine as the server, and the API has to keep listening on `127.0.0.1:9999`, so that the proxy is the only way in. Below are the recommendations for Apache2.

Enable the modules the setup needs:
```Bash
sudo a2enmod proxy proxy_http ssl headers
```

Then create a virtual host, e.g. in `/etc/apache2/sites-available/sombrero.conf`:
```ApacheConf
<VirtualHost *:80>
    ServerName sombrero.example.com
    Redirect permanent / https://sombrero.example.com/
</VirtualHost>

<VirtualHost *:443>
    ServerName sombrero.example.com

    SSLEngine on
    SSLCertificateFile    /etc/letsencrypt/live/sombrero.example.com/fullchain.pem
    SSLCertificateKeyFile /etc/letsencrypt/live/sombrero.example.com/privkey.pem

    RequestHeader unset X-Forwarded-For
    RequestHeader set X-Forwarded-Proto "https"

    ProxyPreserveHost On
    ProxyPass        / http://127.0.0.1:9999/
    ProxyPassReverse / http://127.0.0.1:9999/
</VirtualHost>
```
The `X-Forwarded-Proto` header tells the server that it is reached over HTTPS, which the addresses it hands out, such as the [sharing links](#sharing-links) and the editor's, are then built with.

Enable the site and reload:
```Bash
sudo a2ensite sombrero
sudo apache2ctl configtest
sudo systemctl reload apache2
```

If Apache is itself behind another proxy or a CDN, configure [mod_remoteip](https://httpd.apache.org/docs/current/mod/mod_remoteip.html) with the addresses of those front-ends, so that the entry Apache appends is the real client rather than the hop in front of it.

A Collabora Online server for [editing documents in the browser](#editing-documents-in-the-browser) goes behind the same proxy under a name of its own, with TLS terminated by Apache and the editor's WebSocket routes passed through. It needs one more module:
```Bash
sudo a2enmod proxy_wstunnel
```
and a virtual host of its own, with the certificate lines as above:
```ApacheConf
<VirtualHost *:443>
    ServerName office.example.com

    SSLEngine on
    SSLCertificateFile    /etc/letsencrypt/live/office.example.com/fullchain.pem
    SSLCertificateKeyFile /etc/letsencrypt/live/office.example.com/privkey.pem

    AllowEncodedSlashes NoDecode
    ProxyPreserveHost On

    ProxyPass        /browser http://127.0.0.1:9980/browser retry=0
    ProxyPassReverse /browser http://127.0.0.1:9980/browser
    ProxyPass        /hosting/discovery http://127.0.0.1:9980/hosting/discovery retry=0
    ProxyPassReverse /hosting/discovery http://127.0.0.1:9980/hosting/discovery
    ProxyPass        /hosting/capabilities http://127.0.0.1:9980/hosting/capabilities retry=0
    ProxyPassReverse /hosting/capabilities http://127.0.0.1:9980/hosting/capabilities
    ProxyPassMatch   "/cool/(.*)/ws$" ws://127.0.0.1:9980/cool/$1/ws nocanon
    ProxyPass        /cool/adminws ws://127.0.0.1:9980/cool/adminws
    ProxyPass        /cool http://127.0.0.1:9980/cool
    ProxyPassReverse /cool http://127.0.0.1:9980/cool
</VirtualHost>
```
The editor is then started with `aliasgroup1=https://sombrero.example.com:443` and `extra_params=--o:ssl.enable=false --o:ssl.termination=true`, as in the editing section, and the config file names it as `editor.collabora: https://office.example.com`; `editor.url` may stay out, since the editor reaches this server at the name the browsers use.

## Connecting to the Server
In the guides below, `<SERVER_NET_ADDRESS>` stands for the network address of the SMB server, while `<SHARE_NAME>` is the name of the share registered earlier.

### Windows
1. Right-click on `This PC` icon and choose `Map network drive...` from the popup menu.
2. Type the address of the share in the `Folder` field (`\\<SERVER_NET_ADDRESS>\<SHARE_NAME>`). Pick any drive letter. Check the `Connect using different credentials` box, then click `Finish`.
3. In the next popup window, enter the user credentials (matching one of the registered accounts) and click `OK`.

If Windows doesn't offer you to specify the workgroup name, simply enter `<WORKGROUP>\<USERNAME>` as the username.

Please note: Windows 2000/NT/XP and earlier are not supported. The earliest supported versions are Windows 7/Vista, because this is where the SMB2 protocol was first introduced.

### MacOS
1. In the `Finder` menu choose `Go -> Connect to Server...`.
2. Enter `smb://<SERVER_NET_ADDRESS>/<SHARE_NAME>` as the server name, then click `Connect`.
3. In the next popup window, choose `Connect As: Registered User` and enter the user credentials (matching one of the registered accounts, in form `<WORKGROUP>`\\`<USERNAME>`), then click `Connect`.

### Ubuntu GUI
1. In the file manager (e.g. Nautilus), navigate to `Other Locations`, enter `smb://<SERVER_NET_ADDRESS>/<SHARE_NAME>` in the `Enter server address` field, then click `Connect`.
2. In the next popup window, choose `Connect As: Registered User` and enter the user credentials (matching one of the registered accounts), then click `Connect`.

### Ubuntu CLI
1. If needed, install `cifs-utils` with
```Bash
sudo apt install cifs-utils
```
2. Create a mount path with
```Bash
sudo mkdir /mnt/sia
```
and change the ownership with
```Bash
sudo chown $USER:$USER /mnt/sia
```
3. Mount the share with
```Bash
sudo mount -t cifs //<SERVER_NET_ADDRESS>/<SHARE_NAME> /mnt/sia -o username=<USERNAME>,workgroup=<WORKGROUP>,password=<PASSWORD>,uid=$(id -u),gid=$(id -g),rasize=33554432
```
`uid=$(id -u),gid=$(id -g)` mounts the share under the current user's permissions, while `rasize=33554432` increases the buffer size for streaming media files. Both are optional.

4. To unmount, type
```Bash
sudo umount /mnt/sia
```

## Testing

1. Set up a test database

```Bash
sudo -u postgres psql
```
```SQL
CREATE DATABASE sombrero_test;
CREATE USER sombrero_test_user WITH PASSWORD 'sombrero';
ALTER DATABASE sombrero_test OWNER TO sombrero_test_user;
GRANT ALL PRIVILEGES ON DATABASE sombrero_test TO sombrero_test_user;
\q
```
2. Set environment variables
```Bash
export TEST_DB_HOST=127.0.0.1
export TEST_DB_PORT=5432
export TEST_DB_USER=sombrero_test_user
export TEST_DB_PASSWORD=sombrero
export TEST_DB_NAME=sombrero_test
export TEST_DB_SSLMODE=disable
```
3. Run the tests
```Bash
go test ./... -v
```

## Bug Reporting
Please do not hesitate to open an issue if you discover any bugs.

If the server stops responding, send it a `SIGUSR1` (`kill -USR1 <pid>`) before killing it. It writes the stacks of all its goroutines to the log and keeps running, which usually shows what it is waiting for. Attach that to the issue.

With `debug: true` the API also serves the Go profiles under `/api/debug/pprof/`:
```
curl -u "":<API_PASSWORD> "http://127.0.0.1:9999/api/debug/pprof/goroutine?debug=2"
```
They are only there in the debug mode, because a CPU profile takes 30 seconds and slows the server down while it runs.

## License
Sombrero is licensed under the GNU Affero General Public License v3.0, see [LICENSE](LICENSE). Versions up to 3.0.0 were released under MIT.

## Acknowledgement
This project was supported by a [Sia Foundation](https://sia.tech) grant.
