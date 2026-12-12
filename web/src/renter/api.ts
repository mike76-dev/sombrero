// The renter area's API, served under /renter/api by the same server as the
// page. The calls carry the session cookie the login set.

const base = '/renter/api'

export interface Plan {
  key: string
  name: string
  quotaBytes: number
  price: number
  maxMembers: number
  maxWorkgroups: number
  active: boolean
}

export interface Settings {
  signup: boolean
  currency: string
  termsVersion?: string
  terms: boolean
  share: string
  plans: Plan[]
  siacoin: boolean
  online: boolean
}

export type RenterStatus = 'pending' | 'awaiting_payment' | 'active' | 'past_due' | 'restricted' | 'suspended' | 'closed'

export interface Account {
  email: string
  emailVerified: boolean
  handle: string
  status: RenterStatus
  statusSince: string
  plan: string
  nextPlan?: string
  methodStored: boolean
  paymentMethod?: string
  credit: number
  billingName: string
  billingAddress: string
  country: string
  taxID?: string
  termsVersion?: string
  createdAt: string
}

export interface SignupRequest {
  email: string
  password: string
  plan: string
  handle: string
  billingName: string
  billingAddress: string
  country: string
  taxID: string
  acceptTerms: boolean
}

export class PortalError extends Error {
  status: number

  constructor(message: string, status: number) {
    super(message)
    this.status = status
  }
}

async function call<T = void>(path: string, opts: { method?: string; body?: unknown } = {}): Promise<T> {
  let res: Response
  try {
    res = await fetch(base + path, {
      method: opts.method ?? 'GET',
      headers: opts.body !== undefined ? { 'Content-Type': 'application/json' } : undefined,
      body: opts.body !== undefined ? JSON.stringify(opts.body) : undefined,
    })
  } catch {
    throw new PortalError('The server cannot be reached.', 0)
  }

  if (!res.ok) {
    let message = res.statusText
    try {
      const parsed = await res.json()
      if (typeof parsed === 'string' && parsed) message = parsed
    } catch {
      // The status text stands.
    }
    throw new PortalError(message, res.status)
  }

  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}

export function settings(): Promise<Settings> {
  return call<Settings>('/settings')
}

// terms fetches the terms of service as the HTML the operator published.
export async function terms(): Promise<string> {
  let res: Response
  try {
    res = await fetch(base + '/terms')
  } catch {
    throw new PortalError('The server cannot be reached.', 0)
  }
  if (!res.ok) throw new PortalError(res.status === 404 ? 'The terms of service are not published yet.' : res.statusText, res.status)
  return res.text()
}

// TaxInfo is the tax on the prices for a country: the rate in hundredths of a
// percent, and the note the invoice carries where none or a special one applies.
export interface TaxInfo {
  rate: number
  note?: string
}

export function tax(country: string, taxID: string): Promise<TaxInfo> {
  return call<TaxInfo>('/tax?country=' + encodeURIComponent(country) + '&taxID=' + encodeURIComponent(taxID))
}

export function signup(req: SignupRequest): Promise<Account> {
  return call<Account>('/signup', { method: 'POST', body: req })
}

export function verify(token: string): Promise<Account> {
  return call<Account>('/verify', { method: 'POST', body: { token } })
}

export function resend(email: string): Promise<void> {
  return call('/resend', { method: 'POST', body: { email } })
}

export function login(email: string, password: string): Promise<Account> {
  return call<Account>('/login', { method: 'POST', body: { email, password } })
}

export function logout(): Promise<void> {
  return call('/logout', { method: 'POST' })
}

export function requestReset(email: string): Promise<void> {
  return call('/reset', { method: 'POST', body: { email } })
}

export function setPassword(token: string, password: string): Promise<void> {
  return call('/password', { method: 'POST', body: { token, password } })
}

// changePlan asks for the plan: a dearer one at once, a cheaper one when the
// period ends, the current one to cancel a pending move.
export function changePlan(plan: string): Promise<Account> {
  return call<Account>('/plan', { method: 'POST', body: { plan } })
}

// Usage is what the workgroups hold against the plan's quota, in bytes.
export interface Usage {
  used: number
  quota: number
}

export function usage(): Promise<Usage> {
  return call<Usage>('/usage')
}

// me is the logged-in renter, or null where there is none.
export async function me(): Promise<Account | null> {
  return (await call<Account | undefined>('/me')) ?? null
}

export type InvoiceStatus = 'open' | 'paid' | 'overdue' | 'void' | 'refunded'

// An Invoice's amounts are in the smallest unit of its currency; taxRate is in
// hundredths of a percent.
export interface Invoice {
  number: string
  periodStart: string
  periodEnd: string
  planName: string
  currency: string
  net: number
  taxRate: number
  tax: number
  creditApplied: number
  total: number
  taxNote?: string
  status: InvoiceStatus
  issuedAt: string
  dueAt: string
  paidAt?: string
  received: number
  processing: boolean
}

// A SiacoinQuote is the amount to pay for the rest of an invoice: hastings as a
// decimal string, siacoins spelled out, at the rate of one siacoin in the currency.
export interface SiacoinQuote {
  address: string
  hastings: string
  siacoins: string
  rate: number
  open: number
  received: number
  validUntil: string
}

export function quoteSiacoin(number: string): Promise<SiacoinQuote> {
  return call<SiacoinQuote>('/invoices/' + encodeURIComponent(number) + '/quote', { method: 'POST' })
}

// checkout is where the renter pays the invoice online; the browser is sent there.
export async function checkout(number: string): Promise<string> {
  const res = await call<{ url: string }>('/invoices/' + encodeURIComponent(number) + '/checkout', { method: 'POST' })
  return res.url
}

export function removeMethod(): Promise<void> {
  return call('/method', { method: 'DELETE' })
}

export function invoices(): Promise<Invoice[]> {
  return call<Invoice[]>('/invoices')
}

export function invoice(number: string): Promise<Invoice> {
  return call<Invoice>('/invoices/' + encodeURIComponent(number))
}

// invoicePDF is where the browser fetches the invoice's document.
export function invoicePDF(number: string): string {
  return base + '/invoices/' + encodeURIComponent(number) + '/pdf'
}

export interface Workgroup {
  uuid: string
  name: string
  members: string[]
}

export function workgroups(): Promise<Workgroup[]> {
  return call<Workgroup[]>('/workgroups')
}

// createWorkgroup makes a workgroup named by the suffix, with a first member where one is given.
export function createWorkgroup(suffix: string, username?: string, password?: string): Promise<Workgroup> {
  return call<Workgroup>('/workgroups', { method: 'POST', body: { suffix, username: username ?? '', password: password ?? '' } })
}

export function removeWorkgroup(uuid: string): Promise<void> {
  return call('/workgroups/' + encodeURIComponent(uuid), { method: 'DELETE' })
}

export function addMember(uuid: string, username: string, password: string): Promise<void> {
  return call('/workgroups/' + encodeURIComponent(uuid) + '/members', { method: 'POST', body: { username, password } })
}

export function removeMember(uuid: string, username: string): Promise<void> {
  return call('/workgroups/' + encodeURIComponent(uuid) + '/members/' + encodeURIComponent(username), { method: 'DELETE' })
}

export function setMemberPassword(uuid: string, username: string, password: string): Promise<void> {
  return call('/workgroups/' + encodeURIComponent(uuid) + '/members/' + encodeURIComponent(username) + '/password', { method: 'PUT', body: { password } })
}

// describe is the message of an error, for a banner.
export function describe(e: unknown): string {
  return e instanceof Error ? e.message : String(e)
}
