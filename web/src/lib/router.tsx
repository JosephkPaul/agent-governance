import { type AnchorHTMLAttributes, useSyncExternalStore } from 'react'

// A router for a handful of pages: the path is the only state.

const changed = new EventTarget()

function subscribe(listener: () => void) {
  changed.addEventListener('change', listener)
  window.addEventListener('popstate', listener)
  return () => {
    changed.removeEventListener('change', listener)
    window.removeEventListener('popstate', listener)
  }
}

export function navigate(to: string, replace = false) {
  if (replace) history.replaceState(null, '', to)
  else history.pushState(null, '', to)
  changed.dispatchEvent(new Event('change'))
  if (!replace) window.scrollTo(0, 0)
}

export const usePath = () => useSyncExternalStore(subscribe, () => location.pathname)

// useQuery reads one value of the query string and returns a setter for it.
export function useQuery(name: string, fallback = ''): [string, (value: string) => void] {
  const search = useSyncExternalStore(subscribe, () => location.search)
  const value = new URLSearchParams(search).get(name) ?? fallback
  const set = (next: string) => {
    const all = new URLSearchParams(location.search)
    if (next === fallback) all.delete(name)
    else all.set(name, next)
    const text = all.toString()
    navigate(location.pathname + (text ? `?${text}` : ''), true)
  }
  return [value, set]
}

export function Link({ href, onClick, ...rest }: AnchorHTMLAttributes<HTMLAnchorElement> & { href: string }) {
  return (
    <a
      {...rest}
      href={href}
      onClick={(event) => {
        onClick?.(event)
        if (event.defaultPrevented || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
        event.preventDefault()
        navigate(href)
      }}
    />
  )
}
