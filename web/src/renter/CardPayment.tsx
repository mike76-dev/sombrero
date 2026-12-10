import { useEffect, useState } from 'react'
import { Invoice, checkout, describe } from './api'

// CardPayment sends the renter to the checkout for the invoice and, back from
// it, waits for the payment to be confirmed.
export function CardPayment({ invoice, onRefresh }: { invoice: Invoice; onRefresh: () => void }) {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const returned = new URLSearchParams(location.search).get('paid') === '1'

  // Back from the checkout, the confirmation arrives within moments; the page asks for a minute.
  useEffect(() => {
    if (!returned) return
    let polls = 0
    const id = setInterval(() => {
      onRefresh()
      if (++polls >= 12) clearInterval(id)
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
      <h3 className="card-title">Payment by card</h3>
      {returned ? (
        <p className="muted">The payment is being confirmed. This page updates on its own; the invoice shows as paid once the confirmation has arrived.</p>
      ) : (
        <>
          <div className="row">
            <button className="btn btn-primary" onClick={pay} disabled={busy}>
              Pay by card
            </button>
          </div>
          <p className="muted">The payment is made on a secure page of the card service. The card is kept there for the invoices to come and can be removed on the overview.</p>
        </>
      )}
      {error && <div className="banner banner-error">{error}</div>}
    </div>
  )
}
