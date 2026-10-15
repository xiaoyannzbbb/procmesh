# Internationalization (i18n) Guide

## Overview

ProcMesh Web uses [i18next](https://www.i18next.com/) for internationalization support.

**Supported Languages:**
- English (en) - Default
- Simplified Chinese (zh)

## Adding Translations

### 1. Add translation keys

Edit the appropriate JSON file in `public/locales/{lang}/`:

**public/locales/en/nodes.json:**
```json
{
  "myFeature": {
    "title": "My Feature",
    "description": "This is my feature"
  }
}
```

**public/locales/zh/nodes.json:**
```json
{
  "myFeature": {
    "title": "我的功能",
    "description": "这是我的功能"
  }
}
```

### 2. Use in components

```vue
<template>
  <div>
    <h1>{{ t('nodes:myFeature.title') }}</h1>
    <p>{{ t('nodes:myFeature.description') }}</p>
  </div>
</template>

<script setup lang="ts">
import { useI18n } from '@/lib/useI18n'
const { t } = useI18n(['nodes'])
</script>
```

### 3. Regenerate types

```bash
npm run i18n:types
```

### 4. Verify completeness

```bash
npm run i18n:check
```

## Translation Helpers

### useI18n()

Basic translation composable:

```typescript
const { t, currentLanguage, setLanguage } = useI18n()

// Translate with namespace
t('common:actions.start')

// Change language
await setLanguage('zh')
```

### useErrorHandler()

For error message translation:

```typescript
const { formatError } = useErrorHandler()

try {
  await apiCall()
} catch (err) {
  const message = formatError(err)
  toast.error(message)
}
```

### useProcessState()

For process state translation:

```typescript
const { translateObservedState, translateHealthState } = useProcessState()

const stateLabel = translateObservedState(process.observedState)
```

### useAudit()

For audit log translation:

```typescript
const { formatAuditAction, formatAuditResult } = useAudit()

const actionText = formatAuditAction(event.action, event.metadata)
```

## Namespaces and loading

`common` contains login, navigation, overview, shared controls, and relative time.
`errors` contains detailed error templates and parameter-free error messages.
English copies of these two namespaces are bundled into the entry so the login
page and recovery controls remain readable when HTTP locale requests fail.
Chinese core resources and all business resources use the i18next HTTP backend.
The embedded web server serves locale files with `Cache-Control: no-cache`, so
browsers revalidate resources after a release; hashed JS/CSS assets are immutable.

Business namespaces are `nodes`, `processes`, `processConfig`, `processDetail`,
`processLogs`, `metrics`, `groups`, `backup`, `replica`, `updates`, `users`,
`roles`, `profile`, and `auditPage`. Process states remain in `process`, audit
codes in `audit`. The former `features` fallback has been removed.

Use `useI18n(['nodes'])` (or several namespaces) in the component and list its
page and shared-component dependencies in the route's `i18nNamespaces` meta.
Keys keep their existing prefixes, for example `t('nodes.title')`; an explicit
namespace also works: `t('nodes:nodes.title')`. `common` is always available.
The route guard loads the current page's dependencies before rendering. Previously
visited resources stay cached but are excluded from later language-switch requests.

The shared language controller announces pending loads, keeps the last choice
when requests overlap, and persists only successful choices. Storage failures do
not prevent switching within the session. It also synchronizes the HTML `lang`
attribute with the resolved language. Failed translations fall back to English;
if neither language has a required business bundle, the page is withheld and a
retry control remains visible. Retry reloads only locale resources, never an RPC
write operation. Direct backend reads allow retries after 404 as well as 503.
The router uses the original i18next instance while i18next-vue exposes a proxy.
The controller uses their shared options object as its identity so both observe
the same pending/failure state and current-route dependencies. Regression tests
exercise the root retry UI and switching through the actual Vue plugin.

Use the `formatAge` and `formatPercent` helpers from `useI18n` at render time so
cached data follows the current language. Keep IDs, commands, permission codes,
user logs, and absolute ISO timestamps as data. Freshness must preserve the
separate LIVE, STALE, and UNKNOWN meanings.

## Adding a New Language

1. Register the language code and self-name in `src/lib/languages.json`.
2. Copy every namespace in `public/locales/en/` into the new directory and translate.
3. Run `npm run i18n:types`, `npm run i18n:check`, `npm test`, and `npm run build:check`.
4. Verify login, navigation, error fallback, retries, refresh, and a business page.

The same registry drives detection, the switcher, and the completeness checker.
The checker validates both file sets, string/nonempty leaves, keys, and distinct
interpolation variables (including whitespace and formatting syntax).

## Backend errors

The active ConnectRPC path (`internal/api/connecterr.go`) sends `ErrorInfo` with
`code` and `message`; it currently supplies no interpolation parameters. The
separate gRPC `ErrorDetail` helpers do not change that wire format.

Use `useErrorHandler().formatError(error)` for displayed RPC failures. `tError`
uses a detailed template only when every required parameter is present; otherwise
it uses `errors:generic.CODE`. Unknown errors show a localized generic message,
without private transport diagnostics. Local validation can throw `LocalizedError`
with an explicit translation key. Reviewed disk-protection and store-corruption
causes retain dedicated backup messages; other diagnostics are not echoed.

No protocol change is needed for parameter-free CAS conflict feedback. Adding
safe detailed `expected`/`actual` parameters later requires protocol generation
and actual ConnectRPC decoding tests. Configuration writes still use CAS and
side effects still carry operation IDs.

## Terms

| English | Simplified Chinese |
| --- | --- |
| Owner Agent | 所属 Agent |
| revision | 修订版本 |
| quorum | 法定多数 |
| LIVE | 实时 |
| STALE | 数据已过期 |
| UNKNOWN | 未知 |

## Development Workflow

1. **Add feature in English first**
   - Implement component
   - Use `t()` calls from the start
   - Add keys to `en/*.json`

2. **Add Chinese translations**
   - Translate keys in `zh/*.json`
   - Maintain 1:1 key parity

3. **Verify**
   ```bash
   npm run i18n:check  # Check completeness
   npm run lint        # Check for hardcoded strings
   npm test            # Run unit tests
   npm run test:e2e    # Run E2E tests
   ```

4. **Commit**
   - Include both `en/` and `zh/` files in same commit
   - Regenerate types before committing

## Troubleshooting

### Translation not showing

1. Check namespace is loaded
2. Verify key exists in JSON
3. Check browser console for i18next errors
4. Run `npm run i18n:types` to update types

### ESLint warnings

Hardcoded strings trigger warnings. Either:
- Add to translations and use `t()`
- Use a narrow, documented exception only for protocol/data literals. Accessible labels are user-visible copy too.

### Tests failing

1. Preload namespaces in test setup
2. Set language explicitly in tests; include real core and page resources for i18n assertions
3. Mock i18n for unit tests if needed

Generated types retain literal templates so TypeScript checks known keys and interpolation
parameters. `src/types/i18n.typecheck.ts` contains positive and negative compile-time
examples checked by `vue-tsc` during `build:check`. Runtime `tError` validates dynamic
error codes separately. ESLint checks Vue template copy and accessible labels; script
copy still needs review and behavior tests.

## Resources

- [i18next Documentation](https://www.i18next.com/)
- [i18next-vue](https://github.com/i18next/i18next-vue)
- [Translation Completeness Check](../scripts/check-i18n-completeness.js)
