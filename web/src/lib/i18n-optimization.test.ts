import { flushPromises, mount } from '@vue/test-utils'
import { createInstance } from 'i18next'
import { defineComponent } from 'vue'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { Code, ConnectError } from '@connectrpc/connect'
import { ErrorInfoSchema } from '../gen/procmesh/v1/errors_pb'
import { I18NextVue } from './i18n'
import { useI18n } from './useI18n'
import { useErrorHandler } from './useErrorHandler'
import enCommon from '../../public/locales/en/common.json'
import zhCommon from '../../public/locales/zh/common.json'
import enErrors from '../../public/locales/en/errors.json'
import zhErrors from '../../public/locales/zh/errors.json'

afterEach(() => vi.restoreAllMocks())

async function harness(language = 'zh') {
  const instance = createInstance()
  await instance.init({
    lng: language, fallbackLng: 'en', defaultNS: 'common',
    resources: {
      en: { common: enCommon, errors: enErrors },
      zh: { common: zhCommon, errors: zhErrors },
    },
    interpolation: { escapeValue: false },
  })
  const wrapper = mount(defineComponent({
    setup: () => ({ ...useI18n(), ...useErrorHandler() }),
    template: '<div>{{ currentLanguage }}</div>',
  }), { global: { plugins: [[I18NextVue, { i18next: instance }]] } })
  return { instance, wrapper }
}

describe('localized error and language behavior', () => {
  it('renders the real protobuf conflict without missing placeholders', async () => {
    const { wrapper } = await harness()
    const error = new ConnectError('sensitive diagnostic', Code.FailedPrecondition, undefined, [{
      desc: ErrorInfoSchema, value: { code: 'CONFLICT', message: 'sensitive diagnostic' },
    }])
    expect(wrapper.vm.formatError(error)).toBe('配置冲突，请刷新配置后重试')
  })

  it('uses detailed templates only when every parameter is present', async () => {
    const { wrapper } = await harness()
    expect(wrapper.vm.tError('CONFLICT', 'conflict', { expected: 5, actual: 3 }))
      .toBe('配置冲突：期望版本 5，实际版本 3')
    expect(wrapper.vm.tError('CONFLICT', 'conflict', { expected: 5 }))
      .toBe('配置冲突，请刷新配置后重试')
  })

  it.each(['NOT_FOUND', 'INVALID', 'RATE_LIMITED', 'INCOMPATIBLE_VERSION', 'UNAVAILABLE', 'DENIED', 'TIMEOUT', 'DEGRADED'])(
    'localizes actual backend error %s without placeholders', async code => {
      const { wrapper } = await harness()
      const message = wrapper.vm.tError(code, 'private /sensitive/path')
      expect(message).toMatch(/[\u4e00-\u9fff]/)
      expect(message).not.toMatch(/\{\{|private|errors:/)
    })

  it('uses a localized generic message for unknown transport errors', async () => {
    const { wrapper } = await harness()
    expect(wrapper.vm.formatError(new Error('private /sensitive/path'))).toBe('发生未知错误')
  })

  it('formats cached timestamps in the selected language without changing freshness data', async () => {
    const { wrapper } = await harness()
    expect(wrapper.vm.formatAge(1_000_000, 955_000)).toBe('45 秒前')
    expect(wrapper.vm.formatAge(1_000_000, 880_000)).toBe('2 分钟前')
    expect(wrapper.vm.formatAge(20_000_000, 9_200_000)).toBe('3 小时前')
    expect(wrapper.vm.formatAge(500_000_000, 68_000_000)).toBe('5 天前')
    expect(wrapper.vm.formatAge(1_000_000, 0)).toBe('未知')
    await wrapper.vm.setLanguage('en')
    expect(wrapper.vm.formatAge(1_000_000, 955_000)).toBe('45s ago')
  })

  it('switches successfully when browser storage is unavailable', async () => {
    const { instance, wrapper } = await harness('en')
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new Error('blocked') })
    await expect(wrapper.vm.setLanguage('zh')).resolves.toBeUndefined()
    await flushPromises()
    expect(instance.language).toBe('zh')
    expect(document.documentElement.lang).toBe('zh')
  })
})
