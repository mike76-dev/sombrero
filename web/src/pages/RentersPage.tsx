import { Fragment, useState } from 'react'
import { Invoice, Plan, RenterDetail, RenterRequest, RenterStatus, RenterSummary } from '../api/types'
import {
  addRenterMember,
  adjustCredit,
  createRenter,
  createRenterWorkgroup,
  exportBilling,
  getRenter,
  getSettings,
  invoicePDF,
  issueInvoice,
  listPlans,
  listRenters,
  markInvoicePaid,
  removeWorkgroup,
  setRenterStatus,
  updateRenter,
  voidInvoice,
} from '../api/endpoints'
import { saveBlob } from '../api/client'
import {
  Card,
  CopyButton,
  ErrorBanner,
  Field,
  Flag,
  SuccessBanner,
  formatBytes,
  useApiAction,
  useApiData,
  useReloadOnFocus,
} from '../components/common'
import { formatDate, formatMoney, parseMoney } from '../format'
import { countries } from '../countries'
import { IconButton } from '../icons'

// The list is built once: the names do not change while the page is open.
const countryList = countries()

const statusLabels: Record<RenterStatus, string> = {
  pending: 'Pending',
  awaiting_payment: 'Awaiting payment',
  active: 'Active',
  past_due: 'Past due',
  restricted: 'Restricted',
  suspended: 'Suspended',
  closed: 'Closed',
}

const emptyRequest: RenterRequest = {
  email: '',
  handle: '',
  plan: '',
  billingName: '',
  billingAddress: '',
  country: '',
  taxID: '',
  notes: '',
}

// RenterFields is the part of a renter the operator types: on creation with the
// handle and a password, afterwards without them.
function RenterFields({
  value,
  onChange,
  plans,
  creating,
  disabled,
}: {
  value: RenterRequest
  onChange: (v: RenterRequest) => void
  plans: Plan[]
  creating: boolean
  disabled: boolean
}) {
  const set = (patch: Partial<RenterRequest>) => onChange({ ...value, ...patch })
  return (
    <>
      <div className="grid">
        <Field label="E-mail address">
          <input type="email" name="email" value={value.email} onChange={(e) => set({ email: e.target.value })} autoComplete="email" disabled={disabled} />
        </Field>
        {creating && (
          <Field label="Handle">
            <input
              type="text"
              name="handle"
              value={value.handle}
              onChange={(e) => set({ handle: e.target.value.toLowerCase() })}
              placeholder="3 to 20 letters and digits"
              autoComplete="off"
              disabled={disabled}
            />
          </Field>
        )}
        <Field label="Plan">
          <select value={value.plan} onChange={(e) => set({ plan: e.target.value })} disabled={disabled}>
            {creating && <option value="">Choose a plan</option>}
            {plans.map((p) => (
              <option key={p.key} value={p.key}>
                {p.name}
                {p.active ? '' : ' (retired)'}
              </option>
            ))}
          </select>
        </Field>
        <Field label="Billing name">
          <input type="text" name="billingName" value={value.billingName} onChange={(e) => set({ billingName: e.target.value })} autoComplete="organization" disabled={disabled} />
        </Field>
        <Field label="Country">
          <select name="country" value={value.country} onChange={(e) => set({ country: e.target.value })} autoComplete="country" disabled={disabled}>
            <option value="">Choose a country</option>
            {countryList.map((c) => (
              <option key={c.code} value={c.code}>
                {c.name}
              </option>
            ))}
          </select>
        </Field>
        <Field label="Tax ID">
          <input type="text" name="taxID" value={value.taxID} onChange={(e) => set({ taxID: e.target.value })} autoComplete="off" disabled={disabled} />
        </Field>
        {creating && (
          <Field label="Password (optional)">
            <input
              type="password"
              name="password"
              value={value.password || ''}
              onChange={(e) => set({ password: e.target.value })}
              autoComplete="new-password"
              disabled={disabled}
            />
          </Field>
        )}
      </div>
      <Field label="Billing address">
        <textarea rows={3} name="billingAddress" value={value.billingAddress} onChange={(e) => set({ billingAddress: e.target.value })} autoComplete="street-address" disabled={disabled} />
      </Field>
      <Field label="Notes">
        <textarea rows={2} name="notes" value={value.notes} onChange={(e) => set({ notes: e.target.value })} autoComplete="off" disabled={disabled} />
      </Field>
    </>
  )
}

function requestOf(r: RenterDetail): RenterRequest {
  return {
    email: r.email,
    handle: r.handle,
    plan: r.plan,
    billingName: r.billingName,
    billingAddress: r.billingAddress,
    country: r.country,
    taxID: r.taxID || '',
    notes: r.notes || '',
  }
}

// InvoicesTable lists the invoices with the document of each and, while one
// awaits payment, the operator's ways of settling it.
function InvoicesTable({
  invoices,
  busy,
  onPDF,
  onPaid,
  onVoid,
}: {
  invoices: Invoice[]
  busy: boolean
  onPDF: (inv: Invoice) => void
  onPaid: (inv: Invoice) => void
  onVoid: (inv: Invoice) => void
}) {
  if (invoices.length === 0) return <p className="muted">No invoices yet.</p>
  return (
    <table className="table">
      <thead>
        <tr>
          <th>Number</th>
          <th>Period</th>
          <th>Total</th>
          <th>Status</th>
          <th>Due</th>
          <th></th>
        </tr>
      </thead>
      <tbody>
        {invoices.map((inv) => {
          const unpaid = (inv.status === 'open' || inv.status === 'overdue') && !inv.pendingReference
          return (
            <tr key={inv.id}>
              <td className="mono">{inv.number || 'draft'}</td>
              <td>
                {formatDate(inv.periodStart)} to {formatDate(inv.periodEnd)}
              </td>
              <td>{formatMoney(inv.total, inv.currency)}</td>
              <td>
                {inv.status}
                {inv.status === 'paid' && inv.paidVia && <span className="muted"> ({inv.paidVia})</span>}
                {inv.pendingReference && inv.status !== 'paid' && <span className="muted"> (payment being processed)</span>}
              </td>
              <td>{inv.dueAt ? formatDate(inv.dueAt) : ''}</td>
              <td>
                <div className="row">
                  {inv.number && <IconButton icon="download" label="Download the document" onClick={() => onPDF(inv)} disabled={busy} />}
                  {unpaid && (
                    <button className="btn btn-small" onClick={() => onPaid(inv)} disabled={busy}>
                      Mark paid
                    </button>
                  )}
                  {unpaid && (
                    <button className="btn btn-small btn-danger" onClick={() => onVoid(inv)} disabled={busy}>
                      Void
                    </button>
                  )}
                </div>
              </td>
            </tr>
          )
        })}
      </tbody>
    </table>
  )
}

function RenterDetails({
  id,
  plans,
  currency,
  onChanged,
}: {
  id: number
  plans: Plan[]
  currency: string
  onChanged: () => void
}) {
  const { data: renter, error, reload } = useApiData(() => getRenter(id), [id])
  useReloadOnFocus(reload)
  const details = useApiAction()
  const status = useApiAction()
  const workgroup = useApiAction()
  const member = useApiAction()
  const billing = useApiAction()
  const [creditText, setCreditText] = useState('')
  const [draft, setDraft] = useState<RenterRequest | null>(null)
  const [suffix, setSuffix] = useState('')
  const [newWorkgroup, setNewWorkgroup] = useState({ username: '', password: '' })
  const [newMember, setNewMember] = useState({ workgroup: '', username: '', password: '' })

  if (error) return <ErrorBanner error={error} />
  if (!renter) return <p className="muted">Loading…</p>
  const current = draft || requestOf(renter)
  const closed = renter.status === 'closed'
  const changed = () => {
    reload()
    onChanged()
  }

  const saveDetails = () =>
    details.run(async () => {
      await updateRenter(id, current)
      setDraft(null)
      changed()
    }, 'Renter updated.')

  const moveTo = (to: RenterStatus) => {
    if (to === 'closed' && !window.confirm(`Close the renter ${renter.handle}? Their workgroups and the data in them are deleted.`)) return
    status.run(async () => {
      await setRenterStatus(id, to)
      changed()
    })
  }

  const addWorkgroup = () =>
    workgroup.run(async () => {
      await createRenterWorkgroup(id, suffix.trim(), newWorkgroup.username.trim(), newWorkgroup.password)
      setSuffix('')
      setNewWorkgroup({ username: '', password: '' })
      changed()
    }, 'Workgroup created and connected to the share.')

  const addMember = () =>
    member.run(async () => {
      await addRenterMember(id, newMember.workgroup, newMember.username.trim(), newMember.password)
      setNewMember({ ...newMember, username: '', password: '' })
      changed()
    }, 'Member added.')

  const deleteWorkgroup = (uuid: string, name: string) => {
    if (!window.confirm(`Delete the workgroup ${name} with its members and the data in it?`)) return
    workgroup.run(async () => {
      await removeWorkgroup(uuid)
      changed()
    })
  }

  const issue = () =>
    billing.run(async () => {
      const inv = await issueInvoice(id)
      changed()
      return inv
    }, 'Invoice issued.')

  const download = (inv: Invoice) =>
    billing.run(async () => {
      saveBlob(await invoicePDF(inv.id), `${inv.number}.pdf`)
    })

  const paid = (inv: Invoice) => {
    const reference = window.prompt(`Mark ${inv.number} as paid. Reference of the payment, such as the bank transfer:`)
    if (reference === null) return
    billing.run(async () => {
      await markInvoicePaid(inv.id, reference)
      changed()
    }, 'Invoice marked as paid.')
  }

  const voidIt = (inv: Invoice) => {
    if (!window.confirm(`Void ${inv.number}? Credit it applied is returned to the renter; the period is invoiced anew.`)) return
    billing.run(async () => {
      await voidInvoice(inv.id)
      changed()
    }, 'Invoice voided.')
  }

  const credit = () => {
    // A leading minus takes credit away; the rest is an amount in currency units.
    const negative = creditText.trim().startsWith('-')
    const amount = parseMoney(creditText.trim().replace(/^[-+]/, ''), currency)
    if (amount === null || amount === 0) {
      billing.setError('The adjustment is an amount in the service currency, with a leading minus to take credit away.')
      return
    }
    billing.run(async () => {
      await adjustCredit(id, negative ? -amount : amount)
      setCreditText('')
      changed()
    }, 'Credit adjusted.')
  }

  return (
    <div className="stack">
      <div className="row row-spread">
        <div>
          <strong>{statusLabels[renter.status]}</strong>
          <span className="muted"> since {formatDate(renter.statusSince)}</span>
          {renter.held && <span className="muted"> · held by the operator; the billing run leaves the status alone until Activate</span>}
          <span className="muted"> · credit {formatMoney(renter.credit, currency)}</span>
          {renter.nextPlan && <span className="muted"> · moves to the plan {plans.find((p) => p.key === renter.nextPlan)?.name ?? renter.nextPlan} when the period ends</span>}
        </div>
        {!closed && (
          <div className="row">
            {renter.status !== 'active' && (
              <button className="btn" onClick={() => moveTo('active')} disabled={status.busy}>
                Activate
              </button>
            )}
            {renter.status !== 'restricted' && (
              <button className="btn" onClick={() => moveTo('restricted')} disabled={status.busy}>
                Restrict
              </button>
            )}
            {renter.status !== 'suspended' && (
              <button className="btn" onClick={() => moveTo('suspended')} disabled={status.busy}>
                Suspend
              </button>
            )}
            <button className="btn btn-danger" onClick={() => moveTo('closed')} disabled={status.busy}>
              Close
            </button>
          </div>
        )}
      </div>
      <ErrorBanner error={status.error} />

      <div className="group-label">Details</div>
      <RenterFields value={current} onChange={setDraft} plans={plans} creating={false} disabled={details.busy || closed} />
      {!closed && (
        <div className="row">
          <button className="btn btn-primary" onClick={saveDetails} disabled={details.busy || !draft}>
            Save
          </button>
        </div>
      )}
      <ErrorBanner error={details.error} />
      <SuccessBanner message={details.message} />

      <div className="group-label">
        Workgroups ({renter.workgroups.length} of {renter.planDetails.maxWorkgroups})
      </div>
      {renter.workgroups.length === 0 ? (
        <p className="muted">No workgroups yet.</p>
      ) : (
        <table className="table">
          <thead>
            <tr>
              <th>Name</th>
              <th>Members</th>
              <th>Stored</th>
              <th>Available</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            {renter.workgroups.map((wg) => (
              <tr key={wg.uuid}>
                <td>
                  <strong>{wg.name}</strong>
                  <div className="mono muted">
                    {wg.uuid} <CopyButton value={wg.uuid} />
                  </div>
                </td>
                <td>{wg.members.join(', ') || <span className="muted">none</span>}</td>
                <td>{wg.storage ? formatBytes(wg.storage.used) : <span className="muted">unknown</span>}</td>
                <td>{wg.storage ? formatBytes(wg.storage.remaining) : <span className="muted">unknown</span>}</td>
                <td className="col-expand">
                  {!closed && (
                    <IconButton
                      icon="trash"
                      label="Delete the workgroup"
                      danger
                      onClick={() => deleteWorkgroup(wg.uuid, wg.name || wg.uuid)}
                      disabled={workgroup.busy}
                    />
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {!closed && (
        <>
          <div className="row row-form">
            <Field label="Workgroup suffix (optional)">
              <input
                type="text"
                name="suffix"
                value={suffix}
                onChange={(e) => setSuffix(e.target.value.toLowerCase())}
                placeholder={renter.workgroups.length === 0 ? renter.handle : `${renter.handle}-…`}
                autoComplete="off"
                disabled={workgroup.busy}
              />
            </Field>
            <Field label="First member">
              <input
                type="text"
                name="username"
                value={newWorkgroup.username}
                onChange={(e) => setNewWorkgroup({ ...newWorkgroup, username: e.target.value })}
                autoComplete="off"
                disabled={workgroup.busy}
              />
            </Field>
            <Field label="Password">
              <input
                type="password"
                value={newWorkgroup.password}
                onChange={(e) => setNewWorkgroup({ ...newWorkgroup, password: e.target.value })}
                autoComplete="new-password"
                disabled={workgroup.busy}
              />
            </Field>
            <button
              className="btn btn-primary"
              onClick={addWorkgroup}
              disabled={workgroup.busy || !newWorkgroup.username.trim() || !newWorkgroup.password}
            >
              Add workgroup
            </button>
          </div>
          <ErrorBanner error={workgroup.error} />
          <SuccessBanner message={workgroup.message} />
        </>
      )}

      {!closed && renter.workgroups.length > 0 && (
        <>
          <div className="group-label">
            Members ({renter.workgroups.reduce((n, wg) => n + wg.members.length, 0)} of {renter.planDetails.maxMembers})
          </div>
          <div className="row row-form">
            <Field label="Workgroup">
              <select
                value={newMember.workgroup}
                onChange={(e) => setNewMember({ ...newMember, workgroup: e.target.value })}
                disabled={member.busy}
              >
                <option value="">Choose a workgroup</option>
                {renter.workgroups.map((wg) => (
                  <option key={wg.uuid} value={wg.uuid}>
                    {wg.name}
                  </option>
                ))}
              </select>
            </Field>
            <Field label="Username">
              <input
                type="text"
                name="username"
                value={newMember.username}
                onChange={(e) => setNewMember({ ...newMember, username: e.target.value })}
                autoComplete="off"
                disabled={member.busy}
              />
            </Field>
            <Field label="Password">
              <input
                type="password"
                value={newMember.password}
                onChange={(e) => setNewMember({ ...newMember, password: e.target.value })}
                autoComplete="new-password"
                disabled={member.busy}
              />
            </Field>
            <button
              className="btn btn-primary"
              onClick={addMember}
              disabled={member.busy || !newMember.workgroup || !newMember.username.trim() || !newMember.password}
            >
              Add member
            </button>
          </div>
          <ErrorBanner error={member.error} />
          <SuccessBanner message={member.message} />
        </>
      )}

      <div className="group-label">Invoices</div>
      <InvoicesTable invoices={renter.invoices} busy={billing.busy} onPDF={download} onPaid={paid} onVoid={voidIt} />
      {!closed && (
        <div className="row row-form">
          <button className="btn" onClick={issue} disabled={billing.busy}>
            Issue the next invoice
          </button>
          <Field label={`Credit adjustment (${currency})`}>
            <input
              type="text"
              inputMode="decimal"
              value={creditText}
              onChange={(e) => setCreditText(e.target.value)}
              placeholder="e.g. 10 or -2.50"
              autoComplete="off"
              disabled={billing.busy}
            />
          </Field>
          <button className="btn" onClick={credit} disabled={billing.busy || !creditText.trim()}>
            Adjust credit
          </button>
        </div>
      )}
      <ErrorBanner error={billing.error} />
      <SuccessBanner message={billing.message} />
    </div>
  )
}

function RentersTable({
  renters,
  plans,
  currency,
  onChanged,
}: {
  renters: RenterSummary[]
  plans: Plan[]
  currency: string
  onChanged: () => void
}) {
  const [expanded, setExpanded] = useState<number | null>(null)
  const planName = (key: string) => plans.find((p) => p.key === key)?.name || key
  return (
    <table className="table">
      <thead>
        <tr>
          <th>Handle</th>
          <th>E-mail address</th>
          <th>Plan</th>
          <th>Status</th>
          <th>Workgroups</th>
          <th>Members</th>
          <th>Open</th>
          <th></th>
        </tr>
      </thead>
      <tbody>
        {renters.map((r) => (
          <Fragment key={r.id}>
            <tr
              className={expanded === r.id ? 'row-expandable row-open' : 'row-expandable'}
              onClick={() => setExpanded(expanded === r.id ? null : r.id)}
            >
              <td>
                <strong>{r.handle}</strong>
              </td>
              <td>{r.email}</td>
              <td>{planName(r.plan)}</td>
              <td>
                <Flag on={r.status === 'active'} label={statusLabels[r.status]} />
              </td>
              <td>{r.workgroups}</td>
              <td>{r.members}</td>
              <td>{r.open > 0 ? formatMoney(r.open, currency) : <span className="muted">none</span>}</td>
              <td className="col-expand">
                <IconButton
                  icon={expanded === r.id ? 'chevronUp' : 'chevronDown'}
                  label={expanded === r.id ? 'Hide the details' : 'Show the details'}
                  aria-expanded={expanded === r.id}
                  onClick={(e) => {
                    e.stopPropagation()
                    setExpanded(expanded === r.id ? null : r.id)
                  }}
                />
              </td>
            </tr>
            {expanded === r.id && (
              <tr>
                <td colSpan={8}>
                  <RenterDetails id={r.id} plans={plans} currency={currency} onChanged={onChanged} />
                </td>
              </tr>
            )}
          </Fragment>
        ))}
      </tbody>
    </table>
  )
}

// ExportCard hands out the invoices or the ledger of a month for the books.
function ExportCard() {
  const { run, busy, error } = useApiAction()
  const now = new Date()
  const [month, setMonth] = useState(`${now.getFullYear()}-${String(now.getMonth() + 1).padStart(2, '0')}`)
  const download = (kind: 'invoices' | 'ledger') =>
    run(async () => {
      saveBlob(await exportBilling(month, kind), `${kind}-${month}.csv`)
    })
  return (
    <Card title="Export for the books">
      <div className="row row-form">
        <Field label="Month">
          <input type="month" value={month} onChange={(e) => setMonth(e.target.value)} disabled={busy} />
        </Field>
        <button className="btn" onClick={() => download('invoices')} disabled={busy || !month}>
          Invoices as CSV
        </button>
        <button className="btn" onClick={() => download('ledger')} disabled={busy || !month}>
          Payments received in siacoin as CSV
        </button>
      </div>
      <ErrorBanner error={error} />
    </Card>
  )
}

export function RentersPage() {
  const { data: settings } = useApiData(() => getSettings())
  const { data: plans } = useApiData(() => listPlans())
  const { data, error, busy, reload } = useApiData(() => listRenters())
  useReloadOnFocus(reload)
  const create = useApiAction()
  const [draft, setDraft] = useState<RenterRequest>(emptyRequest)
  const currency = settings?.service?.currency || ''
  const renters = data || []
  const offered = (plans || []).filter((p) => p.active)

  if (settings && !settings.service) {
    return (
      <div className="page">
        <Card>
          <p className="muted">The hosted service is not enabled on this server.</p>
        </Card>
      </div>
    )
  }

  return (
    <div className="page">
      <Card title="Create renter">
        {plans && offered.length === 0 && (
          <p className="muted">Define a plan on the Plans page before creating a renter.</p>
        )}
        <RenterFields value={draft} onChange={setDraft} plans={offered} creating disabled={create.busy} />
        <div className="row">
          <button
            className="btn btn-primary"
            disabled={create.busy || !draft.email || !draft.handle || !draft.plan}
            onClick={() =>
              create.run(async () => {
                await createRenter(draft)
                setDraft(emptyRequest)
                reload()
              }, 'Renter created. Activate the renter and add a workgroup from the list below.')
            }
          >
            Create
          </button>
        </div>
        <ErrorBanner error={create.error} />
        <SuccessBanner message={create.message} />
      </Card>

      <Card
        title={
          <span className="row row-spread">
            <span>Renters{data ? ` (${renters.length})` : ''}</span>
            <IconButton icon="refresh" label="Reload" onClick={reload} disabled={busy} />
          </span>
        }
      >
        <ErrorBanner error={error} />
        {data && renters.length === 0 && <p className="muted">No renters yet.</p>}
        {renters.length > 0 && currency && (
          <RentersTable renters={renters} plans={plans || []} currency={currency} onChanged={reload} />
        )}
      </Card>

      <ExportCard />
    </div>
  )
}
