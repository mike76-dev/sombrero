import { Fragment, useState } from 'react'
import { Plan } from '../api/types'
import { getSettings, listPlans, savePlan } from '../api/endpoints'
import {
  Card,
  ErrorBanner,
  Field,
  Flag,
  SuccessBanner,
  formatBytes,
  useApiAction,
  useApiData,
} from '../components/common'
import { formatMoney, moneyDigits, parseMoney } from '../format'
import { IconButton } from '../icons'

const gigabyte = 1e9

// The form holds a plan as typed: the quota in gigabytes and the price in
// currency units, which are what the operator thinks in.
interface PlanDraft {
  key: string
  name: string
  quota: string
  price: string
  maxMembers: string
  maxWorkgroups: string
  active: boolean
}

function draftOf(plan: Plan | null, currency: string): PlanDraft {
  if (!plan) return { key: '', name: '', quota: '', price: '', maxMembers: '1', maxWorkgroups: '1', active: true }
  return {
    key: plan.key,
    name: plan.name,
    quota: String(plan.quotaBytes / gigabyte),
    price: (plan.price / 10 ** moneyDigits(currency)).toFixed(moneyDigits(currency)),
    maxMembers: String(plan.maxMembers),
    maxWorkgroups: String(plan.maxWorkgroups),
    active: plan.active,
  }
}

// planOf reads the draft back, or says what is wrong with it.
function planOf(d: PlanDraft, currency: string): Plan | string {
  const quota = Number(d.quota.replace(',', '.'))
  const price = parseMoney(d.price, currency)
  const maxMembers = Number(d.maxMembers)
  const maxWorkgroups = Number(d.maxWorkgroups)
  if (!/^[a-z0-9-]{1,32}$/.test(d.key)) return 'The key is 1 to 32 lower-case letters, digits and hyphens.'
  if (!d.name.trim()) return 'The plan needs a name.'
  if (!(quota > 0)) return 'The quota is a number of gigabytes above zero.'
  if (price === null) return 'The price is an amount in the service currency.'
  if (!Number.isInteger(maxMembers) || maxMembers < 1) return 'The plan allows at least one member.'
  if (!Number.isInteger(maxWorkgroups) || maxWorkgroups < 1) return 'The plan allows at least one workgroup.'
  return {
    key: d.key,
    name: d.name.trim(),
    quotaBytes: Math.round(quota * gigabyte),
    price,
    maxMembers,
    maxWorkgroups,
    active: d.active,
  }
}

function PlanForm({
  plan,
  currency,
  onSaved,
}: {
  plan: Plan | null
  currency: string
  onSaved: () => void
}) {
  const [draft, setDraft] = useState(() => draftOf(plan, currency))
  const { run, busy, error, message, setError } = useApiAction()
  const set = (patch: Partial<PlanDraft>) => setDraft((d) => ({ ...d, ...patch }))

  const save = () => {
    const parsed = planOf(draft, currency)
    if (typeof parsed === 'string') {
      setError(parsed)
      return
    }
    run(async () => {
      await savePlan(parsed)
      if (!plan) setDraft(draftOf(null, currency))
      onSaved()
    }, plan ? 'Plan saved. The quota at the indexer follows it.' : 'Plan created. The quota at the indexer follows it.')
  }

  return (
    <div className="stack">
      <div className="grid">
        {!plan && (
          <Field label="Key">
            <input
              type="text"
              value={draft.key}
              onChange={(e) => set({ key: e.target.value.toLowerCase() })}
              placeholder="e.g. team"
              disabled={busy}
            />
          </Field>
        )}
        <Field label="Name">
          <input type="text" value={draft.name} onChange={(e) => set({ name: e.target.value })} disabled={busy} />
        </Field>
        <Field label="Quota (GB)">
          <input type="number" min={1} value={draft.quota} onChange={(e) => set({ quota: e.target.value })} disabled={busy} />
        </Field>
        <Field label={`Price per month (${currency}, net)`}>
          <input type="text" inputMode="decimal" value={draft.price} onChange={(e) => set({ price: e.target.value })} disabled={busy} />
        </Field>
        <Field label="Members">
          <input type="number" min={1} value={draft.maxMembers} onChange={(e) => set({ maxMembers: e.target.value })} disabled={busy} />
        </Field>
        <Field label="Workgroups">
          <input type="number" min={1} value={draft.maxWorkgroups} onChange={(e) => set({ maxWorkgroups: e.target.value })} disabled={busy} />
        </Field>
      </div>
      <label className="checkbox">
        <input type="checkbox" checked={draft.active} disabled={busy} onChange={(e) => set({ active: e.target.checked })} />
        Offered to new renters
      </label>
      <div className="row">
        <button className="btn btn-primary" onClick={save} disabled={busy}>
          {plan ? 'Save' : 'Create'}
        </button>
      </div>
      <ErrorBanner error={error} />
      <SuccessBanner message={message} />
    </div>
  )
}

export function PlansPage() {
  const { data: settings } = useApiData(() => getSettings())
  const { data, error, busy, reload } = useApiData(() => listPlans())
  const [expanded, setExpanded] = useState<string | null>(null)
  const currency = settings?.service?.currency || ''
  const plans = (data || []).slice().sort((a, b) => a.price - b.price || a.key.localeCompare(b.key))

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
      <Card
        title={
          <span className="row row-spread">
            <span>Plans{data ? ` (${plans.length})` : ''}</span>
            <IconButton icon="refresh" label="Reload" onClick={reload} disabled={busy} />
          </span>
        }
      >
        <p className="muted">
          A plan is a storage quota with a monthly price and a limit on workgroups and members.
          Saving a plan writes the matching quota to the indexer.
        </p>
        <ErrorBanner error={error} />
        {data && plans.length === 0 && <p className="muted">No plans defined yet.</p>}
        {plans.length > 0 && currency && (
          <table className="table">
            <thead>
              <tr>
                <th>Key</th>
                <th>Name</th>
                <th>Quota</th>
                <th>Price per month</th>
                <th>Workgroups</th>
                <th>Members</th>
                <th></th>
                <th></th>
              </tr>
            </thead>
            <tbody>
              {plans.map((p) => (
                <Fragment key={p.key}>
                  <tr
                    className={expanded === p.key ? 'row-expandable row-open' : 'row-expandable'}
                    onClick={() => setExpanded(expanded === p.key ? null : p.key)}
                  >
                    <td className="mono">{p.key}</td>
                    <td>
                      <strong>{p.name}</strong>
                    </td>
                    <td>{formatBytes(p.quotaBytes)}</td>
                    <td>{formatMoney(p.price, currency)}</td>
                    <td>{p.maxWorkgroups}</td>
                    <td>{p.maxMembers}</td>
                    <td>
                      <Flag on={p.active} label={p.active ? 'offered' : 'retired'} />
                    </td>
                    <td className="col-expand">
                      <IconButton
                        icon={expanded === p.key ? 'chevronUp' : 'chevronDown'}
                        label={expanded === p.key ? 'Hide the plan' : 'Edit the plan'}
                        aria-expanded={expanded === p.key}
                        onClick={(e) => {
                          e.stopPropagation()
                          setExpanded(expanded === p.key ? null : p.key)
                        }}
                      />
                    </td>
                  </tr>
                  {expanded === p.key && (
                    <tr>
                      <td colSpan={8}>
                        <PlanForm key={p.key} plan={p} currency={currency} onSaved={reload} />
                      </td>
                    </tr>
                  )}
                </Fragment>
              ))}
            </tbody>
          </table>
        )}
      </Card>

      {currency && (
        <Card title="New plan">
          <PlanForm plan={null} currency={currency} onSaved={reload} />
        </Card>
      )}
    </div>
  )
}
