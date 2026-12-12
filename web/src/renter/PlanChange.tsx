import { FormEvent, useEffect, useState } from 'react'
import { Account, Settings, changePlan, describe } from './api'
import { formatBytes, formatMoney } from '../format'

// PlanChange lets the renter move to another plan, telling them when the move
// takes effect and what it costs before they ask for it.
export function PlanChange({ account, config, onChanged }: { account: Account; config: Settings; onChanged: (account: Account) => void }) {
  const [choice, setChoice] = useState(account.nextPlan || account.plan)
  // The account refreshed elsewhere, for example by the billing run, resets the choice.
  useEffect(() => setChoice(account.nextPlan || account.plan), [account.plan, account.nextPlan])
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [notice, setNotice] = useState<string | null>(null)
  const current = config.plans.find((p) => p.key === account.plan)
  const chosen = config.plans.find((p) => p.key === choice)
  const options = config.plans.filter((p) => p.active || p.key === account.plan)
  const managing = account.status === 'active' || account.status === 'past_due'

  if (!managing) return <p className="muted">The plan can be changed once the subscription is active.</p>
  if (!current) return null

  let effect = ''
  if (choice === account.plan) {
    effect = account.nextPlan ? 'The pending move is cancelled and the current plan is retained.' : ''
  } else if (chosen && chosen.price > current.price) {
    effect = 'The plan changes immediately. An invoice for the difference over the remainder of the current period is issued.'
  } else if (chosen && chosen.price < current.price) {
    effect = 'The plan changes at the end of the current period; the following period is invoiced at the new price. Workgroups and members beyond its limits must be removed first.'
  } else {
    effect = 'The plan changes immediately.'
  }
  const unchanged = choice === (account.nextPlan || account.plan)

  const submit = async (e: FormEvent) => {
    e.preventDefault()
    setBusy(true)
    setError(null)
    setNotice(null)
    try {
      const updated = await changePlan(choice)
      onChanged(updated)
      setNotice(updated.nextPlan ? 'The move is scheduled for the end of the current period.' : 'The plan has been changed.')
    } catch (err) {
      setError(describe(err))
    } finally {
      setBusy(false)
    }
  }

  return (
    <form className="renter-form" onSubmit={submit}>
      <div className="row">
        <select value={choice} onChange={(e) => setChoice(e.target.value)} disabled={busy}>
          {options.map((p) => (
            <option key={p.key} value={p.key}>
              {p.name}: {formatBytes(p.quotaBytes)}, {p.maxWorkgroups === 1 ? 'one workgroup' : `${p.maxWorkgroups} workgroups`}, {p.maxMembers === 1 ? 'one member' : `${p.maxMembers} members`},{' '}
              {formatMoney(p.price, config.currency)} per month
            </option>
          ))}
        </select>
        <button className="btn btn-primary" type="submit" disabled={busy || unchanged}>
          Change the plan
        </button>
      </div>
      {effect && <p className="muted">{effect}</p>}
      {error && <div className="banner banner-error">{error}</div>}
      {notice && <div className="banner banner-success">{notice}</div>}
    </form>
  )
}
