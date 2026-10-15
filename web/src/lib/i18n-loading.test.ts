import { afterEach, describe, expect, it, vi } from 'vitest'
import { readFileSync } from 'node:fs'
import { flushPromises, mount } from '@vue/test-utils'
import { defineComponent } from 'vue'

afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  vi.resetModules()
  localStorage.clear()
})

function localeResponse(input: string | URL | Request): Response {
  return new Response(readFileSync(`public${String(input).split('?')[0]}`, 'utf8'), {
    status: 200, headers: { 'Content-Type': 'application/json' },
  })
}

describe('i18n resource loading', () => {
  it('shows route resource failures in the root UI and restores the page on retry', async () => {
    localStorage.setItem('procmesh_language', 'en')
    let failing = true
    vi.stubGlobal('fetch', vi.fn(async (input: string | URL | Request) =>
      failing ? new Response('', { status: 503 }) : localeResponse(input),
    ))
    const { i18n, i18nReady, I18NextVue } = await import('./i18n')
    const { loadRouteTranslations } = await import('./language')
    const { default: App } = await import('../App.vue')
    await i18nReady
    const wrapper = mount(App, {
      global: {
        plugins: [[I18NextVue, { i18next: i18n }]],
        stubs: { RouterView: { template: '<main>Business page</main>' } },
      },
    })
    try {
      await loadRouteTranslations(i18n, ['nodes'])
      await flushPromises()
      expect(wrapper.text()).toContain('Retry translations')
      expect(wrapper.find('main').exists()).toBe(false)
      failing = false
      await wrapper.get('.translation-status button').trigger('click')
      await flushPromises()
      expect(wrapper.find('.translation-status').exists()).toBe(false)
      expect(wrapper.find('main').exists()).toBe(true)
    } finally {
      wrapper.unmount()
    }
  })

  it('uses the current route dependencies when switching through the Vue composable', async () => {
    localStorage.setItem('procmesh_language', 'en')
    const requested: string[] = []
    vi.stubGlobal('fetch', vi.fn(async (input: string | URL | Request) => {
      requested.push(String(input))
      return localeResponse(input)
    }))
    const { i18n, i18nReady, I18NextVue } = await import('./i18n')
    const { loadRouteTranslations } = await import('./language')
    const { useI18n } = await import('./useI18n')
    await i18nReady
    const wrapper = mount(defineComponent({
      setup: () => useI18n(),
      template: '<div>{{ languageState.pending }}</div>',
    }), { global: { plugins: [[I18NextVue, { i18next: i18n }]] } })
    try {
      await loadRouteTranslations(i18n, ['nodes'])
      await loadRouteTranslations(i18n, ['backup'])
      requested.length = 0
      await wrapper.vm.setLanguage('zh')
      expect(requested.sort()).toEqual([
        '/locales/zh/backup.json', '/locales/zh/common.json', '/locales/zh/errors.json',
      ])
      expect(i18n.t('backup:backup.title')).toBe('备份')
    } finally {
      wrapper.unmount()
    }
  })

  it('loads only the current route and caches previously fetched resources', async () => {
    localStorage.setItem('procmesh_language', 'en')
    const requested: string[] = []
    vi.stubGlobal('fetch', vi.fn(async (input: string | URL | Request) => {
      requested.push(String(input))
      return localeResponse(input)
    }))
    const { i18n, i18nReady } = await import('./i18n')
    const { loadRouteTranslations, setLanguage } = await import('./language')
    await i18nReady
    expect(requested).toEqual([])
    await loadRouteTranslations(i18n, ['nodes'])
    expect(requested).toEqual(['/locales/en/nodes.json'])
    await loadRouteTranslations(i18n, ['backup'])
    requested.length = 0
    await setLanguage(i18n, 'zh')
    expect(requested.sort()).toEqual([
      '/locales/zh/backup.json', '/locales/zh/common.json', '/locales/zh/errors.json',
    ])
    expect(i18n.t('backup:backup.title')).toBe('备份')
    requested.length = 0
    await setLanguage(i18n, 'en')
    await loadRouteTranslations(i18n, ['nodes'])
    expect(requested).toEqual([])
  })

  it.each([404, 503])('keeps readable core text on HTTP %s and restores Chinese on retry', async status => {
    localStorage.setItem('procmesh_language', 'zh')
    let failing = true
    vi.stubGlobal('fetch', vi.fn(async (input: string | URL | Request) =>
      failing ? new Response('', { status }) : localeResponse(input),
    ))
    const { i18n, i18nReady } = await import('./i18n')
    const { loadRouteTranslations, languageState, retryTranslations } = await import('./language')
    await i18nReady
    await loadRouteTranslations(i18n)
    expect(i18n.t('login.username')).toBe('Username')
    expect(i18n.t('language.retry')).toBe('Retry translations')
    expect(languageState(i18n)).toMatchObject({ failed: true, blocking: false, pending: false })
    expect(document.documentElement.lang).toBe('en')
    failing = false
    await retryTranslations(i18n)
    expect(i18n.t('login.username')).toBe('用户名')
    expect(languageState(i18n)).toMatchObject({ failed: false, blocking: false })
    expect(document.documentElement.lang).toBe('zh')
  })

  it('blocks a business page when both language bundles fail and recovers on retry', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response('', { status: 503 })))
    const { i18n, i18nReady } = await import('./i18n')
    const { loadRouteTranslations, languageState, retryTranslations } = await import('./language')
    await i18nReady
    await loadRouteTranslations(i18n, ['nodes'])
    expect(languageState(i18n)).toMatchObject({ failed: true, blocking: true })
    vi.stubGlobal('fetch', vi.fn(async (input: string | URL | Request) => localeResponse(input)))
    await retryTranslations(i18n)
    expect(languageState(i18n)).toMatchObject({ failed: false, blocking: false })
    expect(i18n.t('nodes:nodes.title')).toBe('Nodes')
  })

  it('ignores an earlier slow language choice after the latest choice completes', async () => {
    let release!: () => void
    const delay = new Promise<void>(resolve => { release = resolve })
    vi.stubGlobal('fetch', vi.fn(async (input: string | URL | Request) => {
      if (String(input).includes('/zh/')) await delay
      return localeResponse(input)
    }))
    const { i18n, i18nReady } = await import('./i18n')
    const { setLanguage, languageState } = await import('./language')
    await i18nReady
    const first = setLanguage(i18n, 'zh')
    expect(languageState(i18n).pending).toBe(true)
    await setLanguage(i18n, 'en')
    release()
    await first
    expect(i18n.language).toBe('en')
    expect(localStorage.getItem('procmesh_language')).toBe('en')
    expect(document.documentElement.lang).toBe('en')
  })

  it.each(['en-US', 'zh-CN', 'damaged-value'])('normalizes stored language %s', async stored => {
    localStorage.setItem('procmesh_language', stored)
    vi.stubGlobal('fetch', vi.fn(async (input: string | URL | Request) => localeResponse(input)))
    const { i18n, i18nReady } = await import('./i18n')
    await i18nReady
    expect(i18n.language).toBe(stored.startsWith('zh') ? 'zh' : 'en')
  })
})
