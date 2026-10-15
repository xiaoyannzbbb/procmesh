import { execFileSync } from 'node:child_process'
import { mkdtempSync, mkdirSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { describe, expect, it } from 'vitest'

function validate(en: unknown, zh: unknown, extraNamespace = false) {
  const directory = mkdtempSync(join(tmpdir(), 'procmesh-i18n-'))
  try {
    for (const [language, resource] of Object.entries({ en, zh })) {
      mkdirSync(join(directory, language))
      writeFileSync(join(directory, language, 'common.json'), JSON.stringify(resource))
    }
    if (extraNamespace) writeFileSync(join(directory, 'zh', 'extra.json'), '{}')
    return execFileSync(process.execPath, ['scripts/check-i18n-completeness.js', directory], { stdio: 'pipe' }).toString()
  } finally {
    rmSync(directory, { recursive: true, force: true })
  }
}

describe('translation validation', () => {
  it('accepts equivalent repeated and formatted interpolation variables', () => {
    expect(validate({ label: '{{name}} {{name}} {{count, number}}' }, { label: '{{ name }} {{count}}' }))
      .toContain('complete and consistent')
  })
  it.each([null, 123, [], '', '  '])('rejects invalid translation leaves %s', value => {
    expect(() => validate({ label: 'Label' }, { label: value })).toThrow()
  })
  it('rejects extra namespace files', () => {
    expect(() => validate({ label: 'Label' }, { label: '文案' }, true)).toThrow()
  })
  it('rejects mismatched formatted interpolation variables', () => {
    expect(() => validate({ label: '{{count, number}}' }, { label: '{{total}}' })).toThrow()
  })
})
