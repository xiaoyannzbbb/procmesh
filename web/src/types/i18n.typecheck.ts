import type { useI18n } from '../lib/useI18n'

// Compiled by vue-tsc. This function is never called at runtime.
export function checkTranslationTypes(t: ReturnType<typeof useI18n>['t']): void {
  t('actions.start')
  t('errors:CONFLICT', { expected: '5', actual: '3' })
  // @ts-expect-error Unknown translation keys must fail compilation.
  t('common:missing.translation')
  // @ts-expect-error Detailed errors require every interpolation parameter.
  t('errors:CONFLICT', { expected: '5' })
}
