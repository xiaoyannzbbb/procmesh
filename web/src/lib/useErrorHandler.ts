import { useI18n } from './useI18n'
import { extractErrorDetail } from './extractErrorDetail'
import { appCode } from './connecterr'
import { Code, ConnectError } from '@connectrpc/connect'

// Local validation carries a translation key, keeping it distinct from remote
// diagnostic messages which are never safe to display verbatim.
export class LocalizedError extends Error {
  constructor(public readonly key: string) { super(key) }
}

export function useErrorHandler() {
  const { t, tError } = useI18n()

  /**
   * Format an error for display to the user.
   * Translate stable error codes without displaying private transport diagnostics.
   */
  const formatError = (error: unknown): string => {
    if (error instanceof LocalizedError) return t(error.key, { defaultValue: tError('UNKNOWN_ERROR', '') })
    // Try to extract structured error detail
    const detail = extractErrorDetail(error)

    if (detail) {
      return tError(detail.code, detail.message, detail.params)
    }

    const code = appCode(error)
    if (code) return tError(code, '')
    if (error instanceof ConnectError) {
      const transportCodes: Partial<Record<Code, string>> = {
        [Code.Unavailable]: 'UNAVAILABLE',
        [Code.DeadlineExceeded]: 'TIMEOUT',
        [Code.PermissionDenied]: 'DENIED',
        [Code.Unauthenticated]: 'INVALID_CREDENTIALS',
        [Code.NotFound]: 'NOT_FOUND',
        [Code.InvalidArgument]: 'INVALID',
        [Code.ResourceExhausted]: 'RATE_LIMITED',
      }
      return tError(transportCodes[error.code] ?? 'UNKNOWN_ERROR', '')
    }
    return tError('UNKNOWN_ERROR', '')
  }

  return {
    formatError
  }
}
