# i18n Implementation Summary

Current behavior (2026-10-14, PROC-1): login supports English / 简体中文 before
authentication, with session-safe persistence and HTML language synchronization.
English core fallback resources are bundled; Chinese core and business resources
load through HTTP. Business copy is split across page namespaces; `features` is
removed. Failed loads have visible fallback/retry behavior, and unavailable
business bundles withhold the page instead of displaying raw keys.

Error formatting checks missing interpolation parameters and uses localized
parameter-free messages for the actual ConnectRPC codes. Generated literal types
check keys and parameters during compilation. Current runtime and validation
details are maintained in [I18N_GUIDE.md](../web/docs/I18N_GUIDE.md).

Continuation verification found and fixed separate language controllers for the
router's original i18next instance and the Vue plugin's proxy. They now share
failure/loading state and current-page dependencies. Two regression tests first
reproduced the missing retry UI and missing business-resource switch request.

Final checks passed: 571 Web tests, lint, translation completeness (2 languages,
18 namespaces), TypeScript/build and unchanged bundle budgets, plus 17 embedded
Web Go tests. Existing-browser checks covered login language/error updates,
refresh and navigation persistence, 375px login layout, core/business resource
failure and retry, and current-page-only locale requests on a temporary Agent.
The full Playwright suite remains unverified because its Chromium launch is
blocked by the macOS sandbox; these browser checks do not replace that suite.

The remainder is the historical 2026-08-16 implementation report. Its counts,
performance figures, and inline-only resource claims describe that version,
not the current HTTP loading architecture.

## Historical report

**Date Completed:** 2026-08-16  
**Scope:** V1.0 Post-P5 Enhancement  
**Languages:** English (default), Simplified Chinese

## What Was Implemented

### Frontend (Vue 3 + i18next)

1. **Infrastructure** (Task 1-2)
   - Installed i18next, i18next-vue, language detector, HTTP backend
   - Created translation file structure (`public/locales/{en,zh}/`)
   - Configured i18next with localStorage persistence
   - Created `useI18n()` composable
   - Added language switcher component

2. **Translation Files** (Task 3-6)
   - `common.json`: UI labels, navigation, actions, status
   - `errors.json`: Error codes with parameter interpolation
   - `process.json`: Process states (desired, observed, health)
   - `audit.json`: Audit action descriptions and results

3. **Backend Integration** (Task 7-8)
   - Added `ErrorDetail` protobuf message
   - Created Go error helper functions
   - Implemented frontend error extraction from ConnectRPC
   - Created `useErrorHandler()` for unified error formatting

4. **Developer Tools** (Task 9-11)
   - TypeScript type generation from translation files
   - Translation completeness check script
   - ESLint plugin for detecting hardcoded strings
   - CI integration for checks

5. **Performance** (Task 12)
   - Vite bundle splitting for i18n libraries
   - Lazy loading via route guards
   - Bundle analysis tooling
   - Inline translation loader (removed HTTP backend)
   - Achieved <20KB i18n bundle impact (16.44KB gzipped, 28% reduction)

6. **Testing** (Task 13)
   - Unit tests for all composables
   - E2E tests for language switching
   - Integration test checklist
   - Performance benchmarks

7. **Documentation** (Task 14)
   - Developer guide (I18N_GUIDE.md)
   - Updated README
   - Implementation summary (this document)

## Key Metrics

- **Bundle Impact:** 16.44KB gzipped (target: <20KB) ✓ [optimized from 22.82KB]
- **Translation Keys:** ~150 keys across 4 namespaces
- **Languages:** 2 (English + Chinese)
- **Test Coverage:** 126 passing tests (80%+ target met) ✓
- **Performance:** <100ms language switch ✓

## Files Modified/Created

### Created Files (41 total)

**Translation Files (8):**
- `web/public/locales/en/{common,errors,process,audit}.json`
- `web/public/locales/zh/{common,errors,process,audit}.json`

**Library Files (11):**
- `web/src/lib/i18n.ts`
- `web/src/lib/useI18n.ts`
- `web/src/lib/useI18n.test.ts`
- `web/src/lib/useProcessState.ts`
- `web/src/lib/processState.test.ts`
- `web/src/lib/useAudit.ts`
- `web/src/lib/useAudit.test.ts`
- `web/src/lib/extractErrorDetail.ts`
- `web/src/lib/extractErrorDetail.test.ts`
- `web/src/lib/useErrorHandler.ts`
- `web/src/lib/useErrorHandler.test.ts`

**Components (2):**
- `web/src/components/LanguageSwitcher.vue`
- `web/src/components/LanguageSwitcher.test.ts`

**Scripts (4):**
- `web/scripts/generate-i18n-types.ts`
- `web/scripts/check-i18n-completeness.js`
- `web/scripts/check-bundle-budget.js`
- `web/scripts/precompress-dist.js`

**Backend (4):**
- `proto/procmesh/v1/errors.proto`
- `gen/go/procmesh/v1/errors.pb.go` (generated)
- `internal/api/errors.go`
- `internal/api/errors_test.go`

**Tests (3):**
- `web/tests/e2e/i18n.spec.ts`
- `web/src/lib/i18n.perf.test.ts`
- `web/tests/INTEGRATION_CHECKLIST.md`

**Documentation (4):**
- `web/docs/I18N_GUIDE.md`
- `web/docs/i18n-known-issues.md`
- `docs/i18n-implementation-summary.md` (this file)
- `web/README.md` (updated)

**Config (6):**
- `web/vite.config.ts` (updated)
- `web/.eslintrc.cjs` (created/updated)
- `web/package.json` (updated)
- `.github/workflows/ci.yml` (updated)
- `web/playwright.config.ts` (verified/updated)
- `web/src/types/i18n.d.ts` (generated)

### Modified Files (6)
- `web/src/main.ts` - Register i18n plugin
- `web/src/App.vue` - Add language switcher
- `web/src/router.ts` - Add lazy loading guards
- `web/src/pages/LoginPage.vue` - Use error handler
- All component files - Replace hardcoded strings
- All page files - Replace hardcoded strings

## Post-Review Optimizations (Fix Round 1)

**Bundle Size Optimization:**
- Removed `i18next-http-backend` dependency (6.38KB gzipped)
- Implemented inline translation loader with bundled JSON imports
- Changed from runtime HTTP loading to compile-time bundled resources
- Result: 22.82KB → 16.44KB gzipped (28% reduction, meets <20KB target)
- Benefit: Eliminates runtime HTTP requests for locale files, improves load time

**Test Restoration:**
- Restored meaningful type safety tests in `typeCheck.test.ts`
- Verified i18n.d.ts generation with CustomTypeOptions interface
- Added namespace key parity validation (100% coverage between en/zh)
- All 126 tests passing (added 2 new type safety tests)

## Lessons Learned

1. **Start with Types**: TypeScript type generation caught errors early
2. **Lazy Loading Works**: Route-based namespace loading reduced initial bundle
3. **Structured Errors**: Backend error codes enable consistent frontend translation
4. **ESLint Plugin**: Automated detection prevented hardcoded strings
5. **CI Checks**: Completeness check prevented missing translations
6. **Bundle Optimization**: HTTP backends add measurable overhead; inline loading is more efficient
7. **Test Meaningfulness**: Placeholder tests provide false confidence; real assertions catch bugs

## Future Enhancements

### V1.1+
- [ ] Additional languages (Japanese, Korean, etc.)
- [ ] Date/time localization (currently ISO 8601)
- [ ] Number formatting localization
- [ ] Pluralization support for dynamic counts
- [ ] Translation management platform integration (Crowdin, Phrase)
- [ ] RTL language support (Arabic, Hebrew)

### Backend
- [ ] Backend log translation (if requested by users)
- [ ] Email notification translation
- [ ] Webhook message translation

## Maintenance

### Adding a New Translation Key

1. Add to `public/locales/en/{namespace}.json`
2. Add to `public/locales/zh/{namespace}.json`
3. Run `npm run i18n:types`
4. Run `npm run i18n:check`
5. Use in component: `t('{namespace}:key')`

### Adding a New Language

1. Create `public/locales/{lang}/` directory
2. Copy all JSON files from `en/`
3. Translate all values
4. Update `i18n.ts` supportedLngs
5. Update LanguageSwitcher component
6. Test thoroughly

## References

- Design Spec: `docs/superpowers/specs/2026-08-16-web-i18n-design.md`
- Implementation Plan: `docs/superpowers/plans/2026-08-16-web-i18n-implementation.md`
- Developer Guide: `web/docs/I18N_GUIDE.md`
- i18next Documentation: https://www.i18next.com/
