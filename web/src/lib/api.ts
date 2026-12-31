import { useCallback, useEffect, useRef, useState } from 'react'

export class ApiError extends Error {
  constructor(
    readonly status: number,
    message: string,
  ) {
    super(message)
  }
}

// The app listens for this event and shows the sign-in page.
export const signedOut = new EventTarget()

export async function call<T>(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  let response: Response
  try {
    response = await fetch(`/api/v1${path}`, {
      method,
      signal,
      headers: body === undefined ? undefined : { 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
    })
  } catch (error) {
    if (signal?.aborted) throw error
    throw new ApiError(0, 'The platform does not answer. Check that it is running.')
  }
  if (response.status === 204) return undefined as T
  const data = await response.json().catch(() => undefined)
  if (!response.ok) {
    if (response.status === 401 && path !== '/login') signedOut.dispatchEvent(new Event('change'))
    throw new ApiError(response.status, data?.error?.message ?? `The request failed with status ${response.status}.`)
  }
  return data as T
}

export const get = <T>(path: string, signal?: AbortSignal) => call<T>('GET', path, undefined, signal)
export const post = <T = void>(path: string, body: unknown = {}) => call<T>('POST', path, body)
export const put = <T = void>(path: string, body: unknown) => call<T>('PUT', path, body)
export const del = (path: string) => call<void>('DELETE', path)

export interface Loaded<T> {
  data?: T
  error?: string
  loading: boolean
  reload: () => void
}

// useApi loads a path, also in a tab that opens in the background, and keeps it
// fresh while the page is visible. Until new data arrives the old data stays,
// so nothing jumps.
export function useApi<T>(path: string | null, seconds = 0): Loaded<T> {
  const [state, setState] = useState<{ data?: T; error?: string; loading: boolean }>({ loading: path !== null })
  const [round, setRound] = useState(0)
  const reload = useCallback(() => setRound((n) => n + 1), [])

  // biome-ignore lint/correctness/useExhaustiveDependencies: a new round means load again
  useEffect(() => {
    if (path === null) return
    const abort = new AbortController()
    let timer: ReturnType<typeof setTimeout> | undefined
    const load = async (first = false) => {
      try {
        if (first || document.visibilityState === 'visible') {
          const data = await get<T>(path, abort.signal)
          setState({ data, loading: false })
        }
      } catch (error) {
        if (abort.signal.aborted) return
        setState((old) => ({ data: old.data, error: (error as Error).message, loading: false }))
      }
      if (seconds > 0 && !abort.signal.aborted) timer = setTimeout(load, seconds * 1000)
    }
    setState((old) => ({ ...old, loading: true }))
    load(true)
    return () => {
      abort.abort()
      clearTimeout(timer)
    }
  }, [path, seconds, round])

  return { ...state, reload }
}

// useAction runs a change once at a time and keeps its error for display.
export function useAction() {
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const running = useRef(false)
  const run = useCallback(async (action: () => Promise<unknown>): Promise<boolean> => {
    if (running.current) return false
    running.current = true
    setBusy(true)
    setError('')
    try {
      await action()
      return true
    } catch (failure) {
      setError((failure as Error).message)
      return false
    } finally {
      running.current = false
      setBusy(false)
    }
  }, [])
  return { busy, error, run, setError }
}
