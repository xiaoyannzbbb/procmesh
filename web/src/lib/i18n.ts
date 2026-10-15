import i18n from 'i18next'
import I18NextVue from 'i18next-vue'
import LanguageDetector from 'i18next-browser-languagedetector'
import HttpBackend from 'i18next-http-backend'
import enCommon from '../../public/locales/en/common.json'
import enErrors from '../../public/locales/en/errors.json'
import { languages, normalizeLanguage, syncDocumentLanguage } from './language'

const i18nReady = i18n
  .use(HttpBackend)
  .use(LanguageDetector)
  .init({
    fallbackLng: 'en',
    supportedLngs: languages.map(language => language.code),
    defaultNS: 'common',
    ns: ['common', 'errors'],
    fallbackNS: ['common'],
    resources: { en: { common: enCommon, errors: enErrors } },
    partialBundledLanguages: true,
    load: 'languageOnly',
    maxRetries: 0,

    backend: {
      loadPath: `${import.meta.env.BASE_URL}locales/{{lng}}/{{ns}}.json`,
    },

    detection: {
      order: ['localStorage', 'navigator'],
      caches: [],
      lookupLocalStorage: 'procmesh_language',
      convertDetectedLanguage: normalizeLanguage,
    },

    interpolation: {
      escapeValue: false,
    },
  })

i18n.on('languageChanged', () => syncDocumentLanguage(i18n))
void i18nReady.then(() => syncDocumentLanguage(i18n))

export interface I18nInstance {
  t(key: string, options?: Record<string, unknown>): string
  loadNamespaces(namespaces: string[]): Promise<void>
  unloadNamespaces(namespaces: string[]): void
}

const i18nWithMethods: I18nInstance = {
  t: (key: string, options?: Record<string, unknown>): string => {
    return i18n.t(key, options)
  },
  loadNamespaces: async (namespaces: string[]): Promise<void> => {
    await i18n.loadNamespaces(namespaces)
  },
  unloadNamespaces: (namespaces: string[]): void => {
    namespaces.forEach(ns => {
      i18n.removeResourceBundle(i18n.language, ns)
    })
  },
}

export { i18n, i18nReady, I18NextVue, i18nWithMethods }
