# Sombrero Web UI

The web UI is a React + TypeScript single-page app in three parts, built into the server binary and served at the API address, so there is nothing separate to run or deploy. The library, at the root, is for the accounts: it shows them their shares in the browser. The administration, under `/admin`, is for the operator and covers the same ground as the API: workgroups, accounts, shares, access policies, share connections, host bans, and the server statistics. Open `http://127.0.0.1:9999/admin` in a browser and enter the API password (`api.password` from `sombrero.yml`) on the **Settings** page. The renter area, under `/renter`, is for the renters of a server that runs as a [hosted service](../README.md#hosted-service), and is served only then.

## Library

The library is served at the root (`http://127.0.0.1:9999`) and requires the [file API](../README.md#file-api) to be enabled; where it is not, the page says so and points to the administration. An account logs in with its workgroup, by name or UUID, its username and its password, exactly as over SMB; a guest account leaves the password empty. The session lasts 24 hours, and the page returns to the login when it has expired.

The sidebar lists the shares the account may reach, with the rights it holds on each on the overview page. A share opens at its root, and the breadcrumbs above the listing lead back up. The listing shows the name, size and modification time of every file and folder visible to the account, in the browser's time zone, and is sorted by clicking a column heading; folders always come first. Images are shown with a thumbnail in place of their icon, which the server makes on the first request and keeps. A file of a kind the browser displays itself, such as an image, a PDF or a video, opens in a new tab when its name is clicked, and any file is downloaded with the **Download** button; a file the browser cannot display is downloaded from its name as well. A folder is downloaded as a zip archive named after it, with everything in it, from its own **Download** button, the current folder from the one in the toolbar, and a selection of files and folders as one archive from the selection bar. Each location has an address of its own, so a folder can be bookmarked or its link passed to another member of the share.

Where the account may write in a folder, files are uploaded with the **Upload files** button, a folder with everything in it with **Upload folder**, or either by dropping them anywhere on the page, one file at a time with its progress shown; the folders of an uploaded folder are created first. A file that would replace one already there is pointed out before the upload begins, and nothing is sent where a folder is in the way of a file or a file in the way of a folder; a folder is created with **New folder**. Where the account may delete, the menu at the end of a row renames, moves or deletes the file or folder. Moving asks for the destination folder, which must exist; a file or folder is also moved by dragging its row onto a folder in the listing or onto one of the breadcrumbs, and files from outside the browser are uploaded into a folder by dropping them onto its row. Several files and folders are moved or deleted at once by ticking their rows, with Shift to tick a run of them, and using the bar that appears above the listing; dragging a ticked row moves the whole selection. Each item is handled on its own, and one that cannot be moved or deleted is named with the reason and stays ticked. The notice of a rename, a move or a deletion offers **Undo** for a few seconds: a moved or renamed item goes back to where it was, and a deleted file is restored from the version its deletion left, which a purge or a share without versions does not leave. Deleting a file or a folder offers to remove the previous versions as well; without that, a share that retains versions keeps every deleted file as a version, the files of a deleted folder included (see [Previous Versions](../README.md#previous-versions)). The rights are those of the folder: in a folder granted by another workgroup, or a read-only public folder, the actions the account does not hold are not offered, and a file of another account in a read-only folder remains protected.

On a share that retains [previous versions](../README.md#previous-versions), **Versions** in the menu of a file lists them with the time each was last modified, its size, and when and by whom it was replaced. A version is opened or downloaded like a file; where the account may write, it is restored, which keeps the current contents as a version, and kept beyond the limits or released again; where the account may delete, a version is deleted, or all of them at once. **History** in the toolbar lists the times at which the folder has a previous state. Opening one shows the folder as it was at that time, with the files deleted since, and the address carries the time, so such a view can be linked to as well. Nothing in the past can be changed, but a file is opened, downloaded or restored to the present as it was then, deleted files included, and its versions are reached from there.

Where the server names a Collabora Online server (see [Editing Documents in the Browser](../README.md#editing-documents-in-the-browser)), a document, that is a file in an OpenDocument or Microsoft Office format, RTF, Markdown or plain text, has **Edit** on its row, or **View** where the account may not write it. The document opens in the editor, several accounts in it at once where they open the same one, and every save becomes the file's new contents, retained as versions under the usual rule. The editor's close button returns to the folder.

**Open in desktop application** in the menu of a document hands it to the office suite installed on the computer over [WebDAV](../README.md#webdav), for editing where the account may write it and for viewing otherwise. The suite asks for the WebDAV credentials, locks the document while it is open and saves it to the share. The link uses the Office URI schemes, which Microsoft Office registers, and LibreOffice as well where it is set up to handle Microsoft Office documents; see [WebDAV](../README.md#webdav) for the conditions.

**Share link** in the menu of a file lists the [sharing links](../README.md#sharing-links) to it made by the workgroup and makes new ones, lasting or expiring in a day, a week or 30 days. A new link is copied to the clipboard as it is made; any link is copied again or deleted from the list, with the account and time of its creation and its expiry beside it. Whoever holds a link reads the file without an account, as the account that made the link, so the link stops working when that account loses its access.

**Deleted files** above the listing opens the deleted files of the share: every file that is gone but for its versions, the files of deleted folders included, each with its folder, its size and the time and account of its deletion. A file is restored to where it was, its folder made again if it is gone, or deleted permanently together with its versions, one at a time or as a selection; **Undo** in the notice of a restoration returns the file to the deleted files. The list empties as the versions expire.

The search box above the listing finds the files and folders of the whole share whose names contain the text, irrespective of case, among those the account may list, up to 200 of them by path. Each result shows the folder it is in, which opens on a click, and a file opens or downloads from its name as it does in a listing. The address carries the text, so a search can be linked to and refined from its own page.

**Activity** above the listing opens the [activity feed](../README.md#activity-feed) of the share: what the accounts of the workgroup did on it, over SMB, the file API, WebDAV and the editor alike, newest first and day by day. Each entry names the account, says what it did, with the size of an uploaded or restored file, and links the file's folder, or the folder itself; **Show earlier activity** at the end loads the next page.

## Setup wizard

Each of the things above has a page of its own, and the **Setup wizard** page walks through them in the order that gets a client onto a share: workgroup, account, share, connection, access policy. Every step either makes a new one or takes one that is already there, so the wizard is as good for adding an account to an existing setup as for a server with nothing on it yet. It is a way through the same pages, not a separate one: everything it does can be done on the pages themselves, which is also where anything is changed afterwards.

## Pages

### Workgroups

A workgroup is a group of accounts that share a connection to a share, and with it the storage quota of that connection. Create one with or without a name (a named workgroup should only be created, if you're absolutely sure that no other workgroup with that name will ever be created, to avoid name collisions); the UUID is what identifies it, and the page shows it with a copy button. Each workgroup lists its public folders, which every member of the workgroup can see (see [Shared Folders](../README.md#shared-folders) for the details). A public folder can be read-only, in which case only the account that uploaded a file may overwrite or delete it. Each workgroup can also show the folders of other workgroups that are granted to it, with the share and the level of each grant. Deleting a workgroup deletes its accounts too.

### Accounts

Pick a workgroup, then add accounts to it with a username and a password. An account can be a guest account instead, which has no password. A guest reaches only the shares that allow guest access, and there it holds whatever the policies of its workgroup grant it (see [Guest and Anonymous Access](../README.md#guest-and-anonymous-access)). The list shows each account with the shares it can access. Accounts can be deleted one by one, or all at once.

### Shares

A share is a `renterd` bucket or an `indexd` account that clients see as a network drive. For `renterd`, enter the server address, its API password and the bucket. For `indexd`, enter the indexer address and the redundancy as data and parity shards; the account at the indexer is created when a workgroup connects. The remark is free text for your own use.

The list of registered shares shows, for each share, which workgroups are connected and which policies are in place. Two things can be switched on per share: guest access, for the passwordless accounts of a workgroup, and anonymous access, for clients that present no credentials at all and reach only the share's public folder. Anonymous access also has to be allowed in the server config. An `indexd` share can also be left out of the backups that cost something (see [Backups](../README.md#backups)). An `indexd` share offers two maintenance tasks on top: a scan for orphaned slabs, which the share pays for while no file uses them, and a check for fragmented slabs, with the option to repack them (see [Slab Fragmentation](../README.md#slab-fragmentation)).

An access policy grants an account of a workgroup read, write, delete and execute permission on a share.

Under each `indexd` share, the shared folders section lists the folders of the share that are granted to other workgroups, with the level of each grant, and lets you grant a folder to a connected workgroup at one of the four levels, or revoke it (see [Granting Folders to Other Workgroups](../README.md#granting-folders-to-other-workgroups)).

### Connections

A workgroup gets onto a share by connecting to it. For a `renterd` share, this is a single click of **Connect**. An `indexd` share needs an app key. The first time, either click **Request approval**, open the link the page shows and approve the registration with the indexer, or paste a pre-authorized key obtained from the indexer and click **Connect**, which needs no approval. The connection then completes on its own, and the new app key is shown once; the pre-authorized key is spent by that one connection and not kept. Keep it, because reconnecting later means pasting it back in. A workgroup that is already connected to another share on the same indexer reuses the key it has there and needs no approval. It can also borrow another workgroup's key, but then both workgroups share one account at the indexer, including its quota.

Connecting takes a while, since the client warms up a connection to every host, and the page shows which phase it is in. **Disconnect** takes the workgroup off the share again.

### Import

Sombrero can take over the data of a `renterd` server or of another `indexd` account. Pick the share to import into and the account the files should belong to, enter the address and the credentials of the source, and click **Start**. The import runs on the server, so you can leave the page and come back to it later; the page finds the running import again on its own.

If the source is an account on the same indexer, the files are pinned rather than copied. Pinning means that the share's account becomes an owner of the existing objects and pays for them from now on. The data itself is not touched, so this is quick and costs no bandwidth. In all other cases the data has to be copied, i.e. downloaded from the source and uploaded again. `renterd` encrypts its slabs differently, so they cannot be pinned, and an indexer only knows about its own slabs, so data from another indexer has to be copied too. The page tells you for each file which of the two happened. If the indexer refuses to pin a file, the file is copied instead.

**Check the source** connects to the source and tells you what an import would bring over, before you start one. For an `indexd` account, it also tells you whether the slabs carry their file names (see [Slab Metadata](../README.md#slab-metadata)); if they don't, the import can only put them into lost and found.

#### Lost and found

Slabs whose file names cannot be recovered end up as files in `/lost+found`, one file per slab, named after the slab. They hold the data, but nothing says what it was.

You can try to sort these files out with the button at the bottom of the page. The server downloads each slab and looks for files it can recognize by their structure: JPEG, PNG, GIF, HEIC and WebP images, MP4, MOV, M4A, AVI and WAV media, PDFs, and ZIP archives (this includes Office documents). Each file found is placed into `/lost+found/recovered`, named after its position in the slab. No data is uploaded in this process, because a recovered file simply refers to the data that is already in the slab. The recovered part is removed from the slab's file in `/lost+found`, so that folder shrinks to what could not be recognized. If everything in a slab is recognized, its file disappears from `/lost+found`.

Sorting takes a while, since every slab has to be downloaded. It goes in short rounds, and if it is interrupted, clicking the button again continues where it stopped.

Files larger than a slab cannot be recovered this way. Their parts are spread over several slabs, and there is no way to tell which parts belong together. Once you don't need anything in `/lost+found` anymore, delete it. The slabs will be unpinned, and you will stop paying for them.

### Backup

This page shows what the backups are doing and is where a server is restored. What a backup is and how to turn it on is explained in [Backups](../README.md#backups) in the main README.

At the top, the page says where the catalogs go and when they were last written: the folder on this machine, with the newest catalog of each connection and the catalog of the server itself, and the shares, with the newest catalog written into each. An error from the last round is shown here too, for example a connection that was not running when the round came.

**Restore from a catalog** takes a catalog file from your disk. For a catalog of a connection, the server registers the share if it is not there, creates the workgroup with its accounts and their rights, connects to the indexer with the app key in the catalog, and recreates every folder and file. The files point at the data on the network, so nothing is downloaded. If the server already has that connection, the restore is refused; tick the box to add what the connection lacks and leave everything else alone. Mind that a file deleted after the catalog was written comes back too, as long as its data is still on the network, which it is while its slab holds other files. The catalog of the server brings back the shares, the workgroups with their accounts, and the bans, and never changes what is there already.

**Recover from the network** is for a server that has lost everything. Enter the indexer and the app key of the account, and the server looks through the account for the newest catalog the old server wrote into the share, opens it with the key, and restores the share from it. Files written after that catalog are not in it, and a file whose last piece was still waiting to be uploaded comes back with a hole. Run an import of the same account into the restored share afterwards (see [Import](#import)): it brings the newer files over and fills the holes, which the import reports as files made whole. Do that before you scan the restored share for orphaned slabs: until the import has run, the slabs of those newer files have no file to belong to and show up as orphans, and unpinning them would lose the data.

### Bans

The server bans hosts that misbehave, and you can ban a host yourself by its IP address, with an optional reason. The page checks whether a host is banned, lifts a single ban, or clears all bans at once, including the ones the server placed itself.

### Stats

Server statistics across all shares: version, uptime, sessions, data transferred, password and permission errors, how much data is waiting to be uploaded, and how much database space the upload buffers take (see [Upload Backlog](../README.md#upload-backlog)).

### Settings

The address and the password the UI uses to reach the API. The address is `/api` when the UI is served by the server itself, which is the normal case.

### Plans

Shown on a server that runs as a [hosted service](../README.md#hosted-service). The plans the renters choose from, each with its key, name, quota, net price per month, and the number of members per workgroup and of workgroups it allows, and whether it is offered or retired. **New plan** creates one, and a plan in the list is opened for editing; saving a plan writes its quota to the indexer, which is where the capacity is enforced. A retired plan is kept for the renters who are on it and is not offered to new ones.

### Renters

Shown on a server that runs as a hosted service. The list has every renter with their e-mail address, handle, plan, status, the number of workgroups, the data stored and the amount open; it reloads when the tab comes back into view, so that a payment made elsewhere appears without a reload. **Create renter** makes one by hand, as an alternative to the signup: the e-mail address, handle and plan are required, the password is optional, and the billing details, a workgroup suffix and a first member may be given at once. A renter made here starts pending, with no invoice.

A renter opens to their details, which are edited and saved there, and their status with the time it was reached, the credit, and the plan they move to when the period ends, where a change is pending. **Activate** provisions a pending renter at the indexer and makes them active, **Restrict** and **Suspend** move them down the ladder by hand, and **Close** ends the subscription and deletes their accounts at the indexer; a closed renter's data are gone. Below are the workgroups, each with its members and a button to delete it, with the forms to add a workgroup, named after the handle with an optional suffix, and a member to one of them.

The invoices follow, with the number, period, total, status and due date of each, and the document of an issued one to download. **Mark paid** settles an open invoice paid outside the server, for example by bank transfer, and **Void** cancels one, which gives the renter back the credit it used; neither is offered for a paid invoice, which can only be refunded. **Issue the next invoice** bills the period after the last one invoiced ahead of the hourly run. **Adjust credit** adds to or takes from the renter's credit, which the next invoices apply.

**Export for the books** at the end of the page downloads the invoices of a month, or the Siacoin payments received in it, as a CSV file.

## Renter area

The renter area, under `/renter`, is where a renter manages their subscription; the members of their workgroups use the library like any other account. The signup page, at `/renter/signup` where the operator has opened it, asks for the e-mail address, a password, the handle, the plan, the billing details and the acceptance of the terms, and sends a verification link to the address; opening the link logs the renter in and shows the first invoice. The login page takes the e-mail address and the password, and **Forgotten password** sends a link to the address for choosing a new one.

The overview shows the plan with the storage used, the handle, the credit, the payment method stored for the invoices to come, which **Remove the payment method** takes away, and the billing details, which the operator changes on request. **Change the plan** offers the plans on offer: a larger one takes effect at once, with an invoice for the days left of the period, a smaller one when the period ends. The invoices are listed with their status, and each opens to its amounts, its PDF, and, while it is open, the ways to pay it: **Pay online** leads to the payment page of the payment service and returns to the invoice, which updates on its own once the payment is confirmed; **Payment in Siacoin** shows the address and the amount to send, valid for the time stated, and updates as the payment is seen and confirmed. An invoice with a payment under way, such as a direct debit the bank has yet to confirm, says so in place of the payment options.

The workgroups page lists the renter's workgroups with their members, and adds a workgroup, adds a member to one, changes a member's password, or removes either, within the limits of the plan. The terms of service are at `/renter/terms`, as the operator published them.

## Building the UI

The UI is not built as part of `go build`. Release binaries are built by building the UI first and then the server:

```bash
npm --prefix web install
npm --prefix web run build
go build .
```

A server built without this step runs normally and serves the API as usual; only the UI is missing, and it says so if you open it in a browser.

## Development

```bash
cd web
npm install
npm run dev
```

The dev server proxies requests from `/api` and `/files` to the Sombrero server at `http://localhost:9999` (the server does not send CORS headers, so the browser cannot call it cross-origin directly). If the server runs elsewhere:

```bash
SOMBRERO_API_URL=http://my-server:9999 npm run dev
```

Open the printed URL for the library, or with `/admin/` appended for the administration, where you go to **Settings**, enter the API password, and click **Save & test connection**.

## Serving the UI separately

`npm run build` emits the static site to `web/dist`, with the administration in `web/dist/admin`. The server embeds it, but it can also be served by any web server that routes `/api/*` to the Sombrero API port, stripping the `/api` prefix, and `/files/*` to the same port with the prefix kept. Example Apache config (requires `a2enmod proxy proxy_http`):

```apache
<VirtualHost *:80>
    DocumentRoot /path/to/sombrero/web/dist

    <Directory /path/to/sombrero/web/dist>
        Require all granted
        FallbackResource /index.html
    </Directory>

    <Directory /path/to/sombrero/web/dist/admin>
        FallbackResource /admin/index.html
    </Directory>

    ProxyPass /api/ http://127.0.0.1:9999/
    ProxyPassReverse /api/ http://127.0.0.1:9999/
    ProxyPass /files/ http://127.0.0.1:9999/files/
    ProxyPassReverse /files/ http://127.0.0.1:9999/files/
</VirtualHost>
```

Alternatively, set the full API URL (e.g. `http://localhost:9999`) in **Settings**; this only works when the request is not subject to CORS restrictions.

## Notes

* Connecting a workgroup to a share runs in the background, and the Connections page polls `GET /connect/:workgroup/:share` to show which phase it is in. A first-time indexd connection needs no second click: approving the registration with the indexer is what carries it through.
* When a workgroup connects to an indexd share for the first time, the app key it derives is shown once. Store it safely; it is required for reconnecting.
