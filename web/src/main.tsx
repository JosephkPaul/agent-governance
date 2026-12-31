import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { App, applyTheme } from './app'
import { Boundary } from './ui'
import './styles.css'

applyTheme()
const root = document.getElementById('root')
if (root) {
  createRoot(root).render(
    <StrictMode>
      <Boundary>
        <App />
      </Boundary>
    </StrictMode>,
  )
}
