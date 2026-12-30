import { createContext, useContext } from 'react'
import type { Loaded } from './lib/api'
import type { Overview, Role, User } from './lib/types'

interface SignedIn {
  user: User
  can: (role: Role) => boolean
  overview: Loaded<Overview>
}

export const SessionContext = createContext<SignedIn | null>(null)

// useMe returns the person who is signed in.
export function useMe(): SignedIn {
  const session = useContext(SessionContext)
  if (!session) throw new Error('useMe needs a signed-in person')
  return session
}
