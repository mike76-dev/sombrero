import { Workgroup } from '../api/types'
import { getSettings, listRenters } from '../api/endpoints'
import { useApiData } from './common'

// useRenterHandles names the renters by ID on a server that runs the hosted
// service, for the pages that show workgroups of theirs; elsewhere it names nobody.
export function useRenterHandles(): (id: number | undefined) => string | undefined {
  const { data: settings } = useApiData(() => getSettings())
  const service = Boolean(settings?.service)
  const { data: renters } = useApiData(() => (service ? listRenters() : Promise.resolve([])), [service])
  return (id) => (id ? renters?.find((r) => r.id === id)?.handle : undefined)
}

// RenterFlag marks a workgroup that belongs to a renter, naming the renter.
export function RenterFlag({ handle }: { handle: string | undefined }) {
  if (!handle) return null
  return (
    <a className="flag flag-on" href="#renters" title="Managed on the Renters page">
      renter {handle}
    </a>
  )
}

// RenterNote says, below a chosen workgroup, that it is a renter's and where it is managed.
export function RenterNote({ workgroup, handle, what }: { workgroup: Workgroup | undefined; handle: string | undefined; what: string }) {
  if (!workgroup?.renter || !handle) return null
  return (
    <p className="muted">
      This workgroup belongs to the renter <strong>{handle}</strong>. Its {what} are managed on the{' '}
      <a href="#renters">Renters page</a>; what is done here is done on the renter's behalf.
    </p>
  )
}
