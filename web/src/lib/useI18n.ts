import { useTranslation } from 'i18next-vue'
import { computed } from 'vue'
import type { FlatNamespace } from 'i18next'
import { languageState, normalizeLanguage, setLanguage as changeLanguage, type Language } from './language'
import { formatAge as formatRelativeAge } from './freshness'
import enErrors from '../../public/locales/en/errors.json'

export function useI18n(namespaces: FlatNamespace[] = []) {
  const { t, i18next } = useTranslation([...namespaces, 'common'])

  const tError = (code: string, _fallback: string, params?: Record<string, unknown>) => {
    const key = `errors:${code}`
    const template = i18next.getResource(i18next.resolvedLanguage ?? i18next.language, 'errors', code)
      ?? i18next.getResource('en', 'errors', code)
    const variables = typeof template === 'string'
      ? [...template.matchAll(/\{\{\s*-?\s*([^},\s]+)(?:,[^}]*)?\s*\}\}/g)].map(match => match[1]!)
      : []
    if (typeof template === 'string' && variables.every(name => params?.[name] !== undefined && params[name] !== null)) {
      return t(key, { ...params, defaultValue: template })
    }
    const fallback = (enErrors.generic as Record<string, string>)[code] ?? enErrors.UNKNOWN_ERROR
    return t([`errors:generic.${code}`, 'errors:UNKNOWN_ERROR'], { defaultValue: fallback })
  }

  const setLanguage = (lang: Language) => changeLanguage(i18next, lang)

  return {
    t,
    tError,
    currentLanguage: computed(() => normalizeLanguage(i18next.resolvedLanguage ?? i18next.language)),
    setLanguage,
    languageState: languageState(i18next),
    formatAge: (nowMs: number, lastUpdatedUnixMs: number) => formatRelativeAge(nowMs, lastUpdatedUnixMs, t),
    formatPercent: (value: number) => Number.isFinite(value) && value >= 0 ? `${value}%` : t('common:relativeTime.unknown'),
    formatMetricText: (value: string) => value === 'unknown' ? t('common:relativeTime.unknown') : value,
  }
}
