import { useEffect, useState } from 'react'
import { Invoice, SiacoinQuote, describe, quoteSiacoin } from './api'
import { CopyButton } from '../icons'
import { formatMoney } from '../format'

// SiacoinPayment quotes an open invoice in siacoins and watches for the payment:
// while a quote is shown, the invoice is refreshed every half minute.
export function SiacoinPayment({ invoice, onRefresh }: { invoice: Invoice; onRefresh: () => void }) {
  const [quote, setQuote] = useState<SiacoinQuote | null>(null)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [now, setNow] = useState(Date.now())

  const request = async () => {
    setBusy(true)
    setError(null)
    try {
      setQuote(await quoteSiacoin(invoice.number))
      setNow(Date.now())
    } catch (e) {
      setError(describe(e))
    } finally {
      setBusy(false)
    }
  }

  useEffect(() => {
    if (!quote) return
    const id = setInterval(() => {
      setNow(Date.now())
      onRefresh()
    }, 30000)
    return () => clearInterval(id)
  }, [quote, onRefresh])

  // A payment short of the quote leaves a remainder, which is quoted anew.
  useEffect(() => {
    if (quote && invoice.received !== quote.received) {
      quoteSiacoin(invoice.number)
        .then(setQuote)
        .catch((e) => setError(describe(e)))
    }
  }, [quote, invoice.received, invoice.number])

  const expired = quote !== null && new Date(quote.validUntil).getTime() <= now
  return (
    <div className="stack">
      <h3 className="card-title">Payment in Siacoin</h3>
      {invoice.received > 0 && (
        <p className="muted">
          {formatMoney(invoice.received, invoice.currency)} of the invoice has been received so far. The remainder is quoted below.
        </p>
      )}
      {quote === null ? (
        <div className="row">
          <button className="btn btn-primary" onClick={request} disabled={busy}>
            Pay in Siacoin
          </button>
        </div>
      ) : (
        <>
          <table className="table table-kv">
            <tbody>
              <tr>
                <th>Amount</th>
                <td>
                  <strong>{quote.siacoins}</strong> <CopyButton value={quote.siacoins.replace(/ SC$/, '')} />
                </td>
              </tr>
              <tr>
                <th>Address</th>
                <td className="mono">
                  {quote.address} <CopyButton value={quote.address} />
                </td>
              </tr>
              <tr>
                <th>Rate</th>
                <td>
                  1 SC = {quote.rate.toLocaleString(undefined, { maximumSignificantDigits: 4 })} {invoice.currency}
                </td>
              </tr>
              <tr>
                <th>Valid until</th>
                <td>{new Date(quote.validUntil).toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' })}</td>
              </tr>
            </tbody>
          </table>
          {expired ? (
            <div className="row">
              <span className="muted">The quote has expired.</span>
              <button className="btn" onClick={request} disabled={busy}>
                Request a new quote
              </button>
            </div>
          ) : (
            <p className="muted">
              A payment of this amount to the address, sent within the time, settles the invoice at the first confirmation. The page refreshes on its own.
            </p>
          )}
        </>
      )}
      {error && <div className="banner banner-error">{error}</div>}
    </div>
  )
}
