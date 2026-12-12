// Types mirroring the Go structs serialized by the API (see api/api.go
// and the stores package).

export interface Account {
  id: number
  username: string
  password: string
  workgroup: string
}

export interface Share {
  name: string
  type: string
  serverName: string
  password?: string
  bucket?: string
  remark?: string
  createdAt?: string
  dataShards?: number
  parityShards?: number
  // Who the share admits besides the accounts its policies name: the
  // passwordless accounts of a workgroup, and clients presenting no
  // credentials at all. `publicDir` is the one folder the latter may use.
  allowGuest?: boolean
  allowAnonymous?: boolean
  publicDir?: string

  // skipBackup leaves the share out of the backups that cost something: no
  // catalog in it, and its leftover data waits for a full slab.
  skipBackup?: boolean
}

// ShareSettings is what PUT /share/:name changes. serverName is only changed
// when it is given, since a share has no use for an empty one; bucket is only
// a renterd share's to have.
export interface ShareSettings {
  serverName?: string
  bucket?: string
  remark?: string
  allowGuest?: boolean
  allowAnonymous?: boolean
  publicDir?: string
  skipBackup?: boolean
}

// ServerSettings is how the server itself is configured, as far as the UI needs
// to know. Anonymous access has to be allowed here before any share can offer
// it.
export interface ServerSettings {
  mode: string
  anonymous: boolean

  // service is there on a server that runs the hosted service: the currency
  // the plans are priced in and the share the renters connect to.
  service?: ServiceSettings
}

export interface ServiceSettings {
  currency: string
  share: string
}

// A plan is a named quota with a monthly net price in the smallest unit of the
// service's currency. The key names the indexd quota.
export interface Plan {
  key: string
  name: string
  quotaBytes: number
  price: number
  maxMembers: number
  maxWorkgroups: number
  active: boolean
}

export type RenterStatus =
  | 'pending'
  | 'awaiting_payment'
  | 'active'
  | 'past_due'
  | 'restricted'
  | 'suspended'
  | 'closed'

export interface Renter {
  id: number
  email: string
  handle: string
  emailVerifiedAt?: string
  plan: string
  nextPlan?: string
  connectKey?: string
  status: RenterStatus
  statusSince: string
  held: boolean
  billingName: string
  billingAddress: string
  country: string
  taxID?: string
  stripeCustomer?: string
  depositAddress?: string
  credit: number
  termsVersion: string
  termsAcceptedAt?: string
  createdAt: string
  notes?: string
}

// One entry of GET /renters: the renter with what they hold and what they owe
// on open invoices.
export interface RenterSummary extends Renter {
  workgroups: number
  members: number
  open: number
}

export interface WorkgroupStorage {
  used: number
  remaining: number
}

// A renter's workgroup with its members and, where the connection answered,
// what its account at the indexer holds.
export interface RenterWorkgroup extends Workgroup {
  members: string[]
  storage?: WorkgroupStorage
}

export type InvoiceStatus = 'draft' | 'open' | 'paid' | 'overdue' | 'void' | 'refunded'

// An invoice's amounts are in the smallest unit of its currency; the tax rate
// is in hundredths of a percent.
export interface Invoice {
  id: number
  number?: string
  renter: number
  periodStart: string
  periodEnd: string
  plan: string
  planName: string
  currency: string
  net: number
  taxRate: number
  tax: number
  creditApplied: number
  total: number
  taxNote?: string
  status: InvoiceStatus
  issuedAt?: string
  dueAt?: string
  paidAt?: string
  paidVia?: string
  paidReference?: string
  pendingReference?: string
}

export interface RenterDetail extends Renter {
  planDetails: Plan
  workgroups: RenterWorkgroup[]
  invoices: Invoice[]
}

// What POST /renter and PUT /renter/:id take. The password is only taken on
// creation, for a renter the operator sets up by hand.
export interface RenterRequest {
  email: string
  handle: string
  plan: string
  billingName: string
  billingAddress: string
  country: string
  taxID: string
  notes: string
  password?: string
}

export interface PublicDir {
  path: string
  readOnly?: boolean
  caseSensitive?: boolean
}

export interface Workgroup {
  id: number
  uuid: string
  name?: string
  publicDirs?: PublicDir[]
  // renter is the hosted service's renter the workgroup belongs to, if any.
  renter?: number
}

// stores.AccessRights has no json tags, so the fields serialize
// with their Go names.
export interface AccessRights {
  ShareName: string
  AccountID: number
  ReadAccess: boolean
  WriteAccess: boolean
  DeleteAccess: boolean
  ExecuteAccess: boolean
}

export const grantLevels = ['read', 'write', 'delete', 'admin'] as const
export type GrantLevel = (typeof grantLevels)[number]

export interface GrantInfo {
  shareName: string
  path: string
  workgroup: string
  workgroupName?: string
  level: GrantLevel
}

export interface BacklogStats {
  buffered: number
  limit: number
  onDisk: number
}

export interface ServerStats {
  start: string
  fOpens: number
  sOpens: number
  pwErrors: number
  permErrors: number
  bytesSent: number
  bytesRcvd: number
  backlog?: BacklogStats
}

export interface VersionResponse {
  version: string
}

export interface IsBannedResponse {
  banned: boolean
  reason: string
}

export interface WorkgroupResponse {
  uuid: string
  name?: string
}

// What POST /probe found at the address of a share's backend: whether anything
// is listening there, and what looks off about the address itself.
export interface ProbeResponse {
  address: string
  reachable: boolean
  error?: string
  warning?: string
}

export type ConnectState =
  | 'idle'
  | 'awaiting-approval'
  | 'registering'
  | 'connecting'
  | 'connected'
  | 'failed'

// The progress of one workgroup's connection to one share. appKey is the key a
// first-time registration derived: it is reported once, when the attempt reaches
// 'connected', and never again. reusable says that an indexd share can be
// connected from the key the workgroup has for the same indexer, without approval,
// and keyFrom names the other workgroups whose key could be shared instead.
export interface ConnectStatusResponse {
  state: ConnectState
  started?: string
  since?: string
  url?: string
  appKey?: string
  reusable?: boolean
  keyFrom?: AppKeyHolder[]
  error?: string
}

// A workgroup whose app key for an indexer another workgroup can be connected
// with, which puts both on one indexer account and one quota.
export interface AppKeyHolder {
  workgroup: string
  name?: string
}

export interface AppKeyResponse {
  appKey: string
}

// What the backups are set to, and what the tiers that are on have done. A tier
// that is off is left out.
export interface BackupResponse {
  enabled: boolean
  bufferAge: string
  local?: TierStatus
  network?: TierStatus
}

export interface TierStatus {
  path: string
  interval: string
  keep: number
  lastRun?: string
  error?: string
  catalogs: CatalogStatus[]

  // server is the catalog of the server itself, where the tier writes one:
  // the shares, the workgroups with their accounts, and the bans.
  server?: ServerCatalogStatus

  // waiting names the connections whose catalog waits for the connection to
  // come up, which is no failure: the tier comes back for them.
  waiting?: { share: string; workgroup: string }[]
}

export interface ServerCatalogStatus {
  path: string
  size: number
  writtenAt: string
  shares: number
  workgroups: number
  accounts: number
  bans: number
}

// One catalog that was written and what it holds.
export interface CatalogStatus {
  share: string
  workgroup: string
  path: string
  size: number
  writtenAt: string
  directories: number
  files: number
  incomplete: number
  inlined: number
  found?: boolean
}

// A catalog in the backup folder on this machine, by what it says of itself.
export interface StoredCatalog {
  path: string
  kind: 'connection' | 'server'
  share?: string
  workgroup?: string
  writtenAt: string
  size: number
}

// The account to recover from: the indexer it is at and its app key. force
// applies the catalog over a connection the server has already.
export interface RecoverRequest {
  address: string
  appKey: string
  force?: boolean
}

// What a recovery came to: the catalogs found in the account, one per
// connection it serves, and what restoring each did.
export interface RecoverResponse {
  catalogs: RecoveredCatalog[]
}

// One catalog found in the account. error says why it could not be restored.
export interface RecoveredCatalog extends RestoreResponse {
  catalog: string
  error?: string
}

// What restoring a catalog came to. kind says which catalog it was, and the
// counts of the other kind are left out.
export interface RestoreResponse {
  kind: 'connection' | 'server'
  share?: string
  workgroup?: string
  accounts: number
  policies?: number
  directories?: number
  files?: number
  alreadyThere?: number
  incomplete?: number
  shares?: number
  workgroups?: number
  bans?: number

  // missing counts the files left out because their data is no longer in the
  // account, and missingPaths names the first few of them.
  missing?: number
  missingPaths?: string[]
}

// A workgroup's connection to an indexd share, holding the app key of an account
// at server.
export interface Connection {
  workgroup: string
  name?: string
  share: string
  server: string
}

export type ImportState = 'idle' | 'counting' | 'running' | 'done' | 'failed' | 'cancelled'

// What a source holds, from a look at it before anything is taken over. For an
// indexd account, objects is what it has pinned and tagged how many of the ones
// looked at say which files they hold.
export interface ImportProbeResponse {
  source: string
  objects?: number
  looked?: number
  tagged?: number

  // more says the account holds at least that many: the look stops a few pages
  // into the object log rather than counting all of a long one.
  more?: boolean
  warning?: string
}

// What an import of another server's data is to read, and who the files it
// brings over belong to here.
export interface ImportRequest {
  source: 'renterd' | 'indexd'
  address: string
  username: string
  password?: string
  bucket?: string
  appKey?: string
  prefix?: string
  copy?: boolean

  // keyFrom names a connection of this server whose app key reads the source
  // instead of a pasted one.
  keyFrom?: { workgroup: string; share: string }
}

// One import the server has in hand: which workgroup is importing into which
// share, and how it is getting on. It is what a page that does not know where to
// look goes by.
export interface ImportSummary {
  workgroup: string
  share: string
  status: ImportStatusResponse
}

// What to sort out of the objects whose names are gone: whose the recovered
// files are, where to look, and where the round before this one stopped.
export interface ImportSortRequest {
  username: string
  prefix?: string
  after?: string
  limit?: number
}

// What one round of sorting came to. last is where it stopped and more says
// there is further to go.
export interface ImportSortResponse {
  objects: number
  recovered: number
  skipped: number

  // unread counts the slabs that could not be downloaded, and failure says why
  // the first of them could not.
  unread: number
  failure?: string
  bytes: number
  leftover: number
  last?: string
  more?: boolean
}

// The progress of one import. path is the file it has in hand, with fileBytes of
// its fileSize moved so far; pinned is what it took over where it lies, copied
// what it had to move, and waits how often it had to wait for room in the share's
// staging area.
export interface ImportStatusResponse {
  state: ImportState
  source?: string
  started?: string
  since?: string
  path?: string
  fileBytes?: number
  fileSize?: number
  directories: number
  pinned: number
  copied: number
  skipped: number
  failed: number
  bytes: number
  waits: number

  // total is how much the source turned out to hold, counted before any of it
  // was moved, and done how much of it is behind us. slabs says how many of the
  // total are nameless slabs, which come over as lost+found entries, not files.
  total?: number
  slabs?: number
  done: number

  // refused counts the files the indexer would not take over, which were copied
  // instead, and refusal is what it said about the first of them. They are not
  // failures.
  refused: number
  refusal?: string

  // completed counts the files that were there with holes, left by a restore of
  // a catalog written before their data was uploaded, and are now whole.
  completed?: number
  failures?: string[]
  error?: string
}

export interface OrphanedSlab {
  workgroup: string
  key: string
  size: number
  pinnedAt: string
}

export interface OrphansResponse {
  slabs: OrphanedSlab[]
  count: number
  size: number
  // The age, in seconds, a slab had to reach to be reported.
  minAge: number
  // Keyed by the workgroup whose connection could not be scanned.
  errors?: Record<string, string>
}

export interface FragmentedSlab {
  workgroup: string
  key: string
  size: number
  used: number
  wasted: number
  pieces: number
  // The dead space as a fraction of the slab size, between 0 and 1.
  fragmentation: number
}

export interface FragmentationResponse {
  slabs: FragmentedSlab[]
  // Every slab of the share, and the dead space in all of them.
  total: number
  wasted: number
  // The listed slabs alone, i.e. those reaching the threshold.
  fragmented: number
  fragmentedWasted: number
  // The dead space a slab had to hold to be listed, as a fraction.
  threshold: number
  // Keyed by the workgroup whose connection could not be checked.
  errors?: Record<string, string>
}

export interface DefragmentResponse {
  // What one round emptied: the slabs whose contents went back into the upload
  // queue, how much that was, and the dead space those slabs held.
  slabs: number
  moved: number
  reclaimed: number
  // Keyed by the workgroup whose connection could not be repacked.
  errors?: Record<string, string>
}

export interface UnpinOrphansResponse {
  unpinned: number
  freed: number
  failed: number
  errors?: Record<string, string>
}
