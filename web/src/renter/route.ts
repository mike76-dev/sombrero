import { useEffect, useState } from 'react'

// A place in the renter area is a path below /renter: the area itself, the
// signup, the verification and the reset with their tokens, and an invoice by
// its number. Anything else is the area.
export type Route =
  | { page: 'home' }
  | { page: 'signup' }
  | { page: 'login' }
  | { page: 'verify'; token: string }
  | { page: 'reset' }
  | { page: 'password'; token: string }
  | { page: 'invoice'; number: string }
  | { page: 'terms' }

export const root = '/renter'

export function parseRoute(pathname: string): Route {
  const segments = pathname
    .replace(/^\/renter\/?/, '')
    .split('/')
    .filter((s) => s !== '')
    .map((s) => {
      try {
        return decodeURIComponent(s)
      } catch {
        return s
      }
    })
  switch (segments[0]) {
    case 'signup':
      return { page: 'signup' }
    case 'login':
      return { page: 'login' }
    case 'verify':
      return segments[1] ? { page: 'verify', token: segments[1] } : { page: 'home' }
    case 'reset':
      return segments[1] ? { page: 'password', token: segments[1] } : { page: 'reset' }
    case 'invoices':
      return segments[1] ? { page: 'invoice', number: segments[1] } : { page: 'home' }
    case 'terms':
      return { page: 'terms' }
    default:
      return { page: 'home' }
  }
}

export function pathFor(route: Route): string {
  switch (route.page) {
    case 'home':
      return root + '/'
    case 'signup':
      return root + '/signup'
    case 'login':
      return root + '/login'
    case 'verify':
      return root + '/verify/' + encodeURIComponent(route.token)
    case 'reset':
      return root + '/reset'
    case 'password':
      return root + '/reset/' + encodeURIComponent(route.token)
    case 'invoice':
      return root + '/invoices/' + encodeURIComponent(route.number)
    case 'terms':
      return root + '/terms'
  }
}

// navigate moves the page to the route without a reload.
export function navigate(route: Route) {
  history.pushState(null, '', pathFor(route))
  dispatchEvent(new PopStateEvent('popstate'))
}

// useRoute is the route of the page, following the address bar.
export function useRoute(): Route {
  const [route, setRoute] = useState(() => parseRoute(location.pathname))
  useEffect(() => {
    const onChange = () => setRoute(parseRoute(location.pathname))
    addEventListener('popstate', onChange)
    return () => removeEventListener('popstate', onChange)
  }, [])
  return route
}

// Link is an anchor within the area that navigates in place.
export function href(route: Route) {
  return {
    href: pathFor(route),
    onClick: (e: { preventDefault: () => void; metaKey: boolean; ctrlKey: boolean; button: number }) => {
      if (e.metaKey || e.ctrlKey || e.button !== 0) return
      e.preventDefault()
      navigate(route)
    },
  }
}
