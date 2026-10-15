import type { i18n as I18n } from 'i18next'
import { reactive } from 'vue'
import languageRegistry from './languages.json'

export type Language = keyof typeof languageRegistry
export const languages = Object.entries(languageRegistry).map(([code, language]) => ({ ...language, code: code as Language }))
export const LANGUAGE_STORAGE_KEY = 'procmesh_language'

export function normalizeLanguage(value: string | undefined): Language {
  const code = value?.toLowerCase().split('-')[0]
  return languages.some(language => language.code === code) ? code as Language : 'en'
}

type LanguageState = {
  pending: boolean
  failed: boolean
  blocking: boolean
}
type Controller = {
  state: LanguageState
  sequence: number
  desired: Language
  namespaces: string[]
  requests: Map<string, Promise<void>>
}
// i18next-vue exposes a Proxy of the instance. Its options retain the same
// identity, so routes and Vue components must use that shared controller key.
const controllers = new WeakMap<I18n['options'], Controller>()

function controller(instance: I18n): Controller {
  let value = controllers.get(instance.options)
  if (!value) {
    value = {
      state: reactive({ pending: false, failed: false, blocking: false }),
      sequence: 0,
      desired: normalizeLanguage(instance.language),
      namespaces: instance.services.backendConnector?.backend
        ? [...(Array.isArray(instance.options.ns) ? instance.options.ns : ['common'])]
        : Object.keys(instance.store.data.en ?? instance.store.data[instance.language] ?? { common: {} }),
      requests: new Map(),
    }
    controllers.set(instance.options, value)
  }
  return value
}

export function languageState(instance: I18n): LanguageState {
  return controller(instance).state
}

export function syncDocumentLanguage(instance: I18n): void {
  document.documentElement.lang = normalizeLanguage(instance.resolvedLanguage ?? instance.language)
}

// i18next promises resolve on HTTP failures; inspect bundles after the callback.
async function ensureResources(instance: I18n, language: Language, namespaces: string[]): Promise<void> {
  const backend = instance.services.backendConnector?.backend
  if (!backend) return
  const value = controller(instance)
  const requestedLanguages = [...new Set([language, 'en'])]
  await Promise.all(requestedLanguages.flatMap(lng => namespaces.map(namespace => {
    if (instance.hasResourceBundle(lng, namespace)) return Promise.resolve()
    const key = `${lng}|${namespace}`
    let request = value.requests.get(key)
    if (!request) {
      // Read through the backend directly: i18next caches 404 failures permanently
      // even for reloadResources. This also avoids refetching cached English bundles.
      request = new Promise<void>(resolve => {
        backend.read(lng, namespace, (error: unknown, data: unknown) => {
          if (!error && data && typeof data === 'object') instance.addResourceBundle(lng, namespace, data as Record<string, unknown>)
          resolve()
        })
      }).finally(() => value.requests.delete(key))
      value.requests.set(key, request)
    }
    return request
  })))
}

function updateFailure(instance: I18n, value: Controller): void {
  value.state.failed = value.namespaces.some(namespace => !instance.hasResourceBundle(value.desired, namespace))
  value.state.blocking = value.namespaces.some(namespace =>
    !instance.hasResourceBundle(value.desired, namespace) && !instance.hasResourceBundle('en', namespace),
  )
}

export async function setLanguage(instance: I18n, language: Language): Promise<void> {
  const value = controller(instance)
  const sequence = ++value.sequence
  value.desired = normalizeLanguage(language)
  value.state.pending = true
  try {
    await ensureResources(instance, value.desired, value.namespaces)
    if (sequence !== value.sequence) return
    // Only current-route namespaces participate in a switch. Previously visited
    // resources remain cached without adding requests to future switches.
    instance.options.ns = []
    await instance.changeLanguage(value.desired)
    instance.options.ns = value.namespaces
    if (sequence !== value.sequence) return
    syncDocumentLanguage(instance)
    updateFailure(instance, value)
    // Failed choices are session-only so refresh never persists a failed switch.
    if (!value.state.failed) {
      try { localStorage.setItem(LANGUAGE_STORAGE_KEY, value.desired) } catch { /* Session still works. */ }
    }
  } finally {
    if (sequence === value.sequence) value.state.pending = false
  }
}

export async function loadRouteTranslations(instance: I18n, namespaces: string[] = []): Promise<void> {
  const value = controller(instance)
  value.namespaces = [...new Set(['common', 'errors', ...namespaces])]
  await setLanguage(instance, value.desired)
}

export async function retryTranslations(instance: I18n): Promise<void> {
  await setLanguage(instance, controller(instance).desired)
}
