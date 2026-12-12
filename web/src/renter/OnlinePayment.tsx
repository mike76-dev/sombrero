import { useEffect, useState } from 'react'
import { Invoice, checkout, describe } from './api'

// OnlinePayment sends the renter to the checkout for the invoice and, back from
// it, waits for the payment to be confirmed.
export function OnlinePayment({ invoice, onRefresh }: { invoice: Invoice; onRefresh: () => void }) {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [returned, setReturned] = useState(() => new URLSearchParams(location.search).get('paid') === '1')
  const [unconfirmed, setUnconfirmed] = useState(false)

  // Back from the checkout, the confirmation arrives within moments; the page asks for a
  // minute, then offers the payment again, since a reload must not ask forever.
  useEffect(() => {
    if (!returned) return
    history.replaceState(null, '', location.pathname)
    let polls = 0
    const id = setInterval(() => {
      onRefresh()
      if (++polls >= 12) {
        clearInterval(id)
        setReturned(false)
        setUnconfirmed(true)
      }
    }, 5000)
    return () => clearInterval(id)
  }, [returned, onRefresh])

  const pay = async () => {
    setBusy(true)
    setError(null)
    try {
      location.assign(await checkout(invoice.number))
    } catch (e) {
      setError(describe(e))
      setBusy(false)
    }
  }

  return (
    <div className="stack">
      <h3 className="card-title">Online payment</h3>
      {returned ? (
        <p className="muted">The payment is being confirmed. This page updates on its own; the invoice shows as paid once the confirmation has arrived.</p>
      ) : (
        <>
          {unconfirmed && (
            <p className="muted">
              The confirmation of the payment has not arrived yet. The invoice is marked paid as soon as the payment service reports it; please do not
              pay again unless the payment was not made.
            </p>
          )}
          <div className="row">
            <button className="btn btn-primary" onClick={pay} disabled={busy}>
              Pay online
            </button>
          </div>
          <p className="muted">
            The payment is made on a secure page of the payment service, by card or by another method offered there. The payment method is kept for the invoices
            to come and can be removed on the overview.
          </p>
        </>
      )}
      {error && <div className="banner banner-error">{error}</div>}
    </div>
  )
}
