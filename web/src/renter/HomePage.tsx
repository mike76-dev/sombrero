import { useCallback, useEffect, useState } from 'react'
import { Account, Invoice, InvoiceStatus, PortalError, RenterStatus, Settings, Usage, describe, invoice, invoicePDF, invoices, removeMethod, usage } from './api'
import { countryName } from '../countries'
import { formatBytes, formatDate, formatMoney } from '../format'
import { href } from './route'
import { OnlinePayment } from './OnlinePayment'
import { PlanChange } from './PlanChange'
import { SiacoinPayment } from './SiacoinPayment'
import { Workgroups } from './Workgroups'

// statusText says where the subscription stands, for the renter.
export function statusText(status: RenterStatus): string {
  switch (status) {
    case 'pending':
      return 'The e-mail address is not confirmed yet.'
    case 'awaiting_payment':
      return 'The first invoice is open. The subscription begins once it is paid.'
    case 'active':
      return 'The subscription is active.'
    case 'past_due':
      return 'An invoice is overdue. Please settle it to keep the subscription active.'
    case 'restricted':
      return 'An invoice is overdue and the subscription is restricted to reading. Please settle it to restore writing.'
    case 'suspended':
      return 'The subscription is suspended for an overdue invoice. The data is kept; please settle the invoice.'
    case 'closed':
      return 'The subscription is closed.'
  }
}

// invoiceStatusText names the state of an invoice.
function invoiceStatusText(status: InvoiceStatus): string {
  switch (status) {
    case 'open':
      return 'Open'
    case 'paid':
      return 'Paid'
    case 'overdue':
      return 'Overdue'
    case 'void':
      return 'Void'
    case 'refunded':
      return 'Refunded'
  }
}

// percent prints a tax rate given in hundredths of a percent.
function percent(rate: number): string {
  return (rate / 100).toLocaleString(undefined, { maximumFractionDigits: 2 }) + ' %'
}

export function HomePage({ account, config, onLogout, onExpired, onChange }: { account: Account; config: Settings; onLogout: () => void; onExpired: () => void; onChange: (account: Account) => void }) {
  const plan = config.plans.find((p) => p.key === account.plan)
  const next = config.plans.find((p) => p.key === account.nextPlan)
  const [list, setList] = useState<Invoice[] | null>(null)
  const [used, setUsed] = useState<Usage | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [methodBusy, setMethodBusy] = useState(false)

  const dropMethod = async () => {
    if (!window.confirm('Remove the stored payment method? The invoices to come are then paid by hand.')) return
    setMethodBusy(true)
    try {
      await removeMethod()
      onChange({ ...account, methodStored: false, paymentMethod: undefined })
    } catch (e) {
      setError(describe(e))
    } finally {
      setMethodBusy(false)
    }
  }

  // The list and the usage follow the account: a refreshed account may have paid or received an invoice.
  useEffect(() => {
    invoices()
      .then(setList)
      .catch((e) => {
        if (e instanceof PortalError && e.status === 401) onExpired()
        else setError(describe(e))
      })
    usage()
      .then(setUsed)
      .catch(() => setUsed(null))
  }, [account, onExpired])

  return (
    <div className="renter-home">
      <Heading account={account} onLogout={onLogout} />
      <div className="banner">{statusText(account.status)}</div>
      <table className="table table-kv">
        <tbody>
          <tr>
            <th>Plan</th>
            <td>
              {plan ? `${plan.name}, ${formatMoney(plan.price, config.currency)} per month` : account.plan}
              {next && <span className="muted"> (moves to {next.name} when the current period ends)</span>}
            </td>
          </tr>
          <tr>
            <th>Storage</th>
            <td>{used ? `${formatBytes(used.used)} of ${formatBytes(used.quota)} used` : plan ? formatBytes(plan.quotaBytes) : ''}</td>
          </tr>
          <tr>
            <th>Handle</th>
            <td>{account.handle}</td>
          </tr>
          <tr>
            <th>Credit</th>
            <td>{formatMoney(account.credit, config.currency)}</td>
          </tr>
          {config.online && (
            <tr>
              <th>Payment method</th>
              <td>
                {account.methodStored ? (
                  <>
                    {account.paymentMethod ? `${account.paymentMethod} is stored and charged for the invoices to come.` : 'A payment method is stored and charged for the invoices to come.'}{' '}
                    <button className="btn btn-small" onClick={dropMethod} disabled={methodBusy}>
                      Remove the payment method
                    </button>
                  </>
                ) : (
                  'No payment method is stored. The one used for the first online payment is kept.'
                )}
              </td>
            </tr>
          )}
          <tr>
            <th>Billing address</th>
            <td>
              {account.billingName}
              <br />
              {account.billingAddress.split('\n').map((line, i) => (
                <span key={i}>
                  {line}
                  <br />
                </span>
              ))}
              {countryName(account.country)}
              {account.taxID ? <br /> : null}
              {account.taxID ? `Tax ID ${account.taxID}` : null}
            </td>
          </tr>
          <tr>
            <th>Renter since</th>
            <td>{formatDate(account.createdAt)}</td>
          </tr>
        </tbody>
      </table>

      <h2 className="card-title">Plan</h2>
      <PlanChange account={account} config={config} onChanged={onChange} />

      <h2 className="card-title">Invoices</h2>
      {error ? (
        <div className="banner banner-error">{error}</div>
      ) : list === null ? (
        <p className="muted">Loading…</p>
      ) : list.length === 0 ? (
        <p className="muted">No invoice has been issued yet.</p>
      ) : (
        <table className="table">
          <thead>
            <tr>
              <th>Number</th>
              <th>Period</th>
              <th>Due</th>
              <th>Total</th>
              <th>Status</th>
            </tr>
          </thead>
          <tbody>
            {list.map((inv) => (
              <tr key={inv.number}>
                <td>
                  <a {...href({ page: 'invoice', number: inv.number })}>{inv.number}</a>
                </td>
                <td>
                  {formatDate(inv.periodStart)} to {formatDate(inv.periodEnd)}
                </td>
                <td>{formatDate(inv.dueAt)}</td>
                <td>{formatMoney(inv.total, inv.currency)}</td>
                <td>{invoiceStatusText(inv.status)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      <h2 className="card-title">Workgroups</h2>
      {account.status === 'pending' || account.status === 'awaiting_payment' ? (
        <p className="muted">The first workgroup is created when the first invoice is paid.</p>
      ) : (
        <Workgroups account={account} config={config} onExpired={onExpired} />
      )}
    </div>
  )
}

// InvoicePage is where the payment link of an invoice leads: the invoice, its
// document, and the ways to pay it.
export function InvoicePage({ number, account, config, onLogout, onExpired }: { number: string; account: Account; config: Settings; onLogout: () => void; onExpired: () => void }) {
  const [inv, setInv] = useState<Invoice | null>(null)
  const [error, setError] = useState<string | null>(null)

  const load = useCallback(() => {
    invoice(number)
      .then(setInv)
      .catch((e) => {
        if (e instanceof PortalError && e.status === 401) onExpired()
        else if (e instanceof PortalError && e.status === 404) setError('There is no invoice with this number on your subscription.')
        else setError(describe(e))
      })
  }, [number, onExpired])
  useEffect(() => {
    setInv(null)
    setError(null)
    load()
  }, [load])
  const open = inv !== null && (inv.status === 'open' || inv.status === 'overdue') && inv.total > 0

  return (
    <div className="renter-home">
      <Heading account={account} onLogout={onLogout} />
      <h2 className="card-title">Invoice {number}</h2>
      {error ? (
        <div className="banner banner-error">{error}</div>
      ) : inv === null ? (
        <p className="muted">Loading…</p>
      ) : (
        <>
          <table className="table table-kv">
            <tbody>
              <tr>
                <th>Status</th>
                <td>
                  {invoiceStatusText(inv.status)}
                  {inv.paidAt ? `, on ${formatDate(inv.paidAt)}` : ''}
                </td>
              </tr>
              <tr>
                <th>Service</th>
                <td>
                  {inv.planName}, {formatDate(inv.periodStart)} to {formatDate(inv.periodEnd)}
                </td>
              </tr>
              <tr>
                <th>Net</th>
                <td>{formatMoney(inv.net, inv.currency)}</td>
              </tr>
              <tr>
                <th>Tax ({percent(inv.taxRate)})</th>
                <td>{formatMoney(inv.tax, inv.currency)}</td>
              </tr>
              {inv.creditApplied > 0 && (
                <tr>
                  <th>Credit applied</th>
                  <td>{formatMoney(-inv.creditApplied, inv.currency)}</td>
                </tr>
              )}
              <tr>
                <th>Total due</th>
                <td>
                  <strong>{formatMoney(inv.total, inv.currency)}</strong>
                </td>
              </tr>
              <tr>
                <th>Issued</th>
                <td>{formatDate(inv.issuedAt)}</td>
              </tr>
              <tr>
                <th>Due</th>
                <td>{formatDate(inv.dueAt)}</td>
              </tr>
            </tbody>
          </table>
          {inv.taxNote && <p className="muted">{inv.taxNote}</p>}
          <div className="row">
            <a className="btn" href={invoicePDF(inv.number)} target="_blank" rel="noopener">
              Open the PDF
            </a>
          </div>
          {open && inv.processing && (
            <p className="muted">
              A payment for this invoice is being processed. The invoice is marked paid once the payment service has confirmed it, which can take several days for a
              direct debit.
            </p>
          )}
          {open && !inv.processing && config.online && <OnlinePayment invoice={inv} onRefresh={load} />}
          {open && !inv.processing && config.siacoin && <SiacoinPayment invoice={inv} onRefresh={load} />}
          {open && !config.online && !config.siacoin && <p className="muted">The payment options for this invoice are not available yet.</p>}
        </>
      )}
      <div className="renter-links">
        <a {...href({ page: 'home' })}>Back to the overview</a>
      </div>
    </div>
  )
}

function Heading({ account, onLogout }: { account: Account; onLogout: () => void }) {
  return (
    <div className="row row-spread">
      <span>
        <strong>{account.email}</strong>
      </span>
      <button className="btn btn-small" onClick={onLogout}>
        Log out
      </button>
    </div>
  )
}
