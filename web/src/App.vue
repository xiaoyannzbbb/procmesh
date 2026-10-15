<script setup lang="ts">
import { useI18n } from './lib/useI18n'
import { i18n } from './lib/i18n'
import { retryTranslations } from './lib/language'
const { t, languageState } = useI18n()
</script>

<template>
  <div id="app">
    <div v-if="languageState.failed || languageState.pending" class="translation-status" role="status">
      <span>{{ t(languageState.pending ? 'common:language.loading' : 'common:language.loadFailed') }}</span>
      <button v-if="languageState.failed" type="button" class="btn" :disabled="languageState.pending" @click="retryTranslations(i18n)">
        {{ t('common:language.retry') }}
      </button>
    </div>
    <RouterView v-if="!languageState.blocking" />
  </div>
</template>

<style scoped>
.translation-status {
  display: flex;
  justify-content: center;
  align-items: center;
  flex-wrap: wrap;
  gap: 0.75rem;
  padding: 0.75rem;
  background: var(--color-card);
  border-bottom: 1px solid var(--color-border);
  color: var(--color-text);
}
</style>

