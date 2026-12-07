import assert from 'node:assert/strict'
import { after, afterEach, before } from 'node:test'

import { chromium } from 'playwright'

import { launchWebEntry } from '../../launch-web-entry.mjs'
import { basePath, waitUntil } from './helpers.mjs'
import { createMockBackend } from './mock-backend.mjs'

export const host = '127.0.0.1'

export async function listenServer(server, port = 0) {
  await new Promise((resolve, reject) => {
    const onError = (error) => reject(error)
    const onListening = () => {
      server.off('error', onError)
      resolve()
    }
    server.once('error', onError)
    server.listen(port, host, onListening)
  })
  const address = server.address()
  assert.equal(typeof address, 'object')
  return `http://${host}:${address.port}`
}

export async function closeServer(server) {
  if (!server?.listening) return
  const closed = new Promise((resolve) => server.close(resolve))
  server.closeAllConnections?.()
  await closed
}

export async function stopProcess(child) {
  if (!child || child.exitCode !== null || child.signalCode !== null) return
  await new Promise((resolve) => {
    let settled = false
    const finish = () => {
      if (settled) return
      settled = true
      clearTimeout(forceKillTimer)
      resolve()
    }
    const forceKillTimer = setTimeout(() => {
      if (child.exitCode === null && child.signalCode === null) {
        child.kill('SIGKILL')
      }
    }, 2_000)
    forceKillTimer.unref?.()
    child.once('exit', finish)
    child.kill('SIGTERM')
    if (child.exitCode !== null || child.signalCode !== null) {
      finish()
    }
  })
}

export function createBrowserSuite({ proxyTimeout = '5s' } = {}) {
  const backend = createMockBackend({ host })
  const activeProcesses = new Set()
  const extraServers = new Set()

  let browser = null
  let defaultTargetPromise = null

  async function spawnWebEntry({ frameAncestors } = {}) {
    const logs = []
    let stdoutBuffer = ''
    const child = launchWebEntry({
      cwd: process.cwd(),
      listenAddress: `${host}:0`,
      backendURL: backend.url,
      basePath,
      frameAncestors,
      proxyTimeout,
    })
    activeProcesses.add(child)
    child.once('exit', () => {
      activeProcesses.delete(child)
    })

    try {
      const boundAddress = await new Promise((resolve, reject) => {
        let settled = false
        const finish = (fn, value) => {
          if (settled) return
          settled = true
          clearTimeout(timer)
          child.off('exit', onExit)
          fn(value)
        }
        const onExit = () => {
          finish(reject, new Error(`Web entry exited during startup:\n${logs.join('')}`))
        }
        const timer = setTimeout(() => {
          finish(reject, new Error(`Timed out waiting for Web entry listener:\n${logs.join('')}`))
        }, 8_000)
        timer.unref?.()
        child.once('exit', onExit)
        child.stdout.on('data', (chunk) => {
          const text = String(chunk)
          logs.push(text)
          if (!settled) {
            stdoutBuffer += text
            const match = stdoutBuffer.match(/listening address=([^\s]+)[^\n]*\n/)
            if (match) {
              finish(resolve, match[1])
            }
          }
        })
        child.stderr.on('data', (chunk) => {
          logs.push(String(chunk))
        })
      })
      const origin = `http://${boundAddress}`
      await waitUntil(async() => {
        if (child.exitCode !== null || child.signalCode !== null) {
          throw new Error(`Web entry exited during startup:\n${logs.join('')}`)
        }
        try {
          const response = await fetch(`${origin}/health_check`, {
            signal: AbortSignal.timeout(300),
          })
          await response.arrayBuffer()
          return response.ok
        } catch {
          return false
        }
      }, `Timed out starting Web entry:\n${logs.join('')}`)

      return {
        origin,
        child,
        stop: () => stopProcess(child),
      }
    } catch (error) {
      await stopProcess(child)
      throw error
    }
  }

  async function getTarget() {
    if (!defaultTargetPromise) {
      defaultTargetPromise = spawnWebEntry({ frameAncestors: undefined })
        .then((instance) => instance.origin)
        .catch((error) => {
          defaultTargetPromise = null
          throw error
        })
    }
    return defaultTargetPromise
  }

  async function startCustomWebEntry({ frameAncestors }) {
    return spawnWebEntry({ frameAncestors })
  }

  async function withCustomWebEntry({ frameAncestors }, fn) {
    const instance = await startCustomWebEntry({ frameAncestors })
    try {
      return await fn(instance.origin)
    } finally {
      await instance.stop()
    }
  }

  async function withPage(optionsOrFn, maybeFn) {
    const options = typeof optionsOrFn === 'function' ? undefined : optionsOrFn
    const fn = typeof optionsOrFn === 'function' ? optionsOrFn : maybeFn
    const page = await browser.newPage({ reducedMotion: 'reduce', ...options })
    try {
      return await fn(page)
    } finally {
      if (!page.isClosed()) {
        await page.unrouteAll({ behavior: 'ignoreErrors' }).catch(() => {})
        await page.close()
      }
    }
  }

  async function listen(server, port = 0) {
    const origin = await listenServer(server, port)
    extraServers.add(server)
    return origin
  }

  async function closeTrackedServer(server) {
    extraServers.delete(server)
    await closeServer(server)
  }

  before(async() => {
    await backend.start()
    browser = await chromium.launch({ headless: true })
  }, { timeout: 30_000 })

  afterEach(() => {
    backend.reset()
  })

  after(async() => {
    backend.reset()
    await browser?.close()
    browser = null
    defaultTargetPromise = null
    await Promise.all([...activeProcesses].map(stopProcess))
    activeProcesses.clear()
    await Promise.all([...extraServers].map(closeServer))
    extraServers.clear()
    await backend.close()
  }, { timeout: 30_000 })

  return {
    backend,
    get browser() {
      return browser
    },
    getTarget,
    startCustomWebEntry,
    withCustomWebEntry,
    withPage,
    listen,
    closeServer: closeTrackedServer,
  }
}
