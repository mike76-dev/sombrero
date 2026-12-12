export function formatBytes(n: number): string {
  if (n < 1000) return `${n} B`
  const units = ['KB', 'MB', 'GB', 'TB', 'PB']
  let value = n
  let i = -1
  while (value >= 1000 && i < units.length - 1) {
    value /= 1000
    i++
  }
  return `${value.toFixed(2)} ${units[i]}`
}

// moneyDigits is how many decimals the currency has, which says what its
// smallest unit is: two for most, none for some.
export function moneyDigits(currency: string): number {
  try {
    return new Intl.NumberFormat(undefined, { style: 'currency', currency }).resolvedOptions().maximumFractionDigits ?? 2
  } catch {
    return 2
  }
}

// formatMoney shows an amount the API gives in the smallest unit of the currency.
export function formatMoney(amount: number, currency: string): string {
  const value = amount / 10 ** moneyDigits(currency)
  try {
    return new Intl.NumberFormat(undefined, { style: 'currency', currency }).format(value)
  } catch {
    return `${value.toFixed(2)} ${currency}`
  }
}

// parseMoney reads an amount typed in currency units into the smallest unit,
// or returns null for something that is not a number.
export function parseMoney(text: string, currency: string): number | null {
  const trimmed = text.trim()
  // Either mark may separate the decimals, but only one, and never a grouping of thousands.
  if ((trimmed.match(/[.,]/g) ?? []).length > 1 || /[.,]\d{3}$/.test(trimmed)) return null
  const value = Number(trimmed.replace(',', '.'))
  if (trimmed === '' || !isFinite(value) || value < 0) return null
  return Math.round(value * 10 ** moneyDigits(currency))
}

const dateFormat = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium' })
const dayFormat = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeZone: 'UTC' })

// formatDate shows the day of a time the API returned. A day without a time of
// its own, as the billing periods are, is the same day in every zone.
export function formatDate(iso: string): string {
  const t = new Date(iso)
  if (isNaN(t.getTime())) return ''
  return iso.endsWith('T00:00:00Z') ? dayFormat.format(t) : dateFormat.format(t)
}

const timeFormat = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'short' })
const exactFormat = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'medium' })

// formatTime shows a time the API returned, which is in UTC, in the browser's zone.
export function formatTime(iso: string): string {
  const t = new Date(iso)
  return isNaN(t.getTime()) ? '' : timeFormat.format(t)
}

// formatTimeExact is formatTime to the second, for times that may differ by less than a minute.
export function formatTimeExact(iso: string): string {
  const t = new Date(iso)
  return isNaN(t.getTime()) ? '' : exactFormat.format(t)
}
