<script setup lang="ts">
import { useErrorHandler } from "../lib/useErrorHandler";

import { computed, onUnmounted, ref, watch, type ComponentPublicInstance } from "vue";
import { withTarget } from "../lib/headers";
import { useLogClient } from "../lib/rpc/process";
import { session } from "../lib/session";
import { useI18n } from "../lib/useI18n";
import { isPinnedToBottom, pinToBottom } from "./logWindowScroll";

const { t } = useI18n(["processLogs"]);
const { formatError } = useErrorHandler();

const props = withDefaults(
  defineProps<{
    idOrName: string;
    targetNodeId: string;
    instances?: string[];
    redirectStderr?: boolean;
    logPathPending?: boolean;
  }>(),
  { instances: () => [], redirectStderr: false, logPathPending: false },
);

const logs = useLogClient();
const streamName = ref("stdout");
const instanceId = ref("");
const logText = ref("");
const errorText = ref("");
const streaming = ref(false);
const busy = ref(false);
const logWindow = ref<HTMLElement | null>(null);
const followBottom = ref(true);
let abort: AbortController | null = null;

const canDownload = computed(() => (session.value?.permissions ?? []).includes("process.logs.download"));
const targetOpts = computed(() => ({ headers: withTarget(props.targetNodeId) }));

function stopStream(): void {
  abort?.abort();
  abort = null;
  streaming.value = false;
}

function setLogWindow(el: Element | ComponentPublicInstance | null): void {
  logWindow.value = el instanceof HTMLElement ? el : null;
}

function onLogScroll(): void {
  const el = logWindow.value;
  if (!el) {
    return;
  }
  followBottom.value = isPinnedToBottom(el);
}

function stickToBottomIfFollowing(): void {
  const el = logWindow.value;
  if (el && followBottom.value) {
    pinToBottom(el);
  }
}

watch(logText, () => {
  stickToBottomIfFollowing();
}, { flush: "post" });

onUnmounted(() => {
  stopStream();
});

async function tail(): Promise<void> {
  stopStream();
  errorText.value = "";
  busy.value = true;
  try {
    const out = await logs.tailLogs(
      {
        idOrName: props.idOrName,
        instanceId: instanceId.value,
        stream: streamName.value,
        lines: 100,
      },
      targetOpts.value,
    );
    logText.value = (out.lines ?? []).join("\n");
  } catch (err) {
    errorText.value = formatError(err);
  } finally {
    busy.value = false;
  }
}

async function startStream(): Promise<void> {
  stopStream();
  errorText.value = "";
  const ac = new AbortController();
  abort = ac;
  streaming.value = true;
  try {
    const iter = logs.streamLogs(
      {
        idOrName: props.idOrName,
        instanceId: instanceId.value,
        stream: streamName.value,
      },
      { ...targetOpts.value, signal: ac.signal },
    );
    const dec = new TextDecoder();
    for await (const chunk of iter) {
      if (chunk.data?.byteLength) {
        logText.value += dec.decode(chunk.data, { stream: true });
      }
      if (chunk.eof) {
        break;
      }
    }
  } catch (err) {
    if (!ac.signal.aborted) {
      errorText.value = formatError(err);
    }
  } finally {
    if (abort === ac) {
      streaming.value = false;
      abort = null;
    }
  }
}

async function download(): Promise<void> {
  if (!canDownload.value) {
    return;
  }
  errorText.value = "";
  busy.value = true;
  try {
    const parts: BlobPart[] = [];
    const iter = logs.downloadLogs(
      {
        idOrName: props.idOrName,
        instanceId: instanceId.value,
        stream: streamName.value,
      },
      targetOpts.value,
    );
    for await (const chunk of iter) {
      if (chunk.data?.byteLength) {
        parts.push(chunk.data.slice());
      }
    }
    const blob = new Blob(parts, { type: "text/plain" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = `${props.idOrName}-${streamName.value || "stdout"}.log`;
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(url);
  } catch (err) {
    errorText.value = formatError(err);
  } finally {
    busy.value = false;
  }
}

void tail();
</script>

<template>
  <section class="card">
    <div class="title-row">
      <h2>{{ t("processLogs.title") }}</h2>
      <div class="controls">
        <label class="field">
          <span>{{ t("processLogs.stream") }}</span>
          <select v-model="streamName" class="input" @change="tail">
            <option value="stdout">{{ t("processLogs.stdout") }}</option>
            <option value="stderr">{{ t("processLogs.stderr") }}</option>
          </select>
        </label>
        <label class="field">
          <span>{{ t("processLogs.instance") }}</span>
          <select v-model="instanceId" class="input" @change="tail">
            <option value="">{{ t("processLogs.allInstances") }}</option>
            <option v-for="id in instances" :key="id" :value="id">{{ id }}</option>
          </select>
        </label>
        <button type="button" class="btn" :disabled="busy || !targetNodeId" @click="tail">{{ t("processLogs.tail") }}</button>
        <button type="button" class="btn" :disabled="streaming || !targetNodeId" @click="startStream">{{ t("processLogs.streamButton") }}</button>
        <button v-if="streaming" type="button" class="btn" @click="stopStream">{{ t("processLogs.stop") }}</button>
        <button
          v-if="canDownload"
          type="button"
          class="btn"
          :disabled="busy || !targetNodeId"
          @click="download"
        >
          {{ t("processLogs.download") }}
        </button>
      </div>
    </div>
    <p v-if="streamName === 'stderr' && redirectStderr && !logPathPending" class="muted" role="status">
      {{ t("processLogs.stderrMerged") }}
    </p>
    <p v-else-if="streamName === 'stderr' && redirectStderr && logPathPending" class="muted" role="status">
      {{ t("processLogs.stderrMergePending") }}
    </p>
    <p v-if="errorText" class="error" role="alert">{{ errorText }}</p>
    <pre :ref="setLogWindow" class="log-window" tabindex="0" @scroll="onLogScroll">{{ logText }}</pre>
  </section>
</template>

<style scoped>
.card {
  display: flex;
  flex: 1;
  flex-direction: column;
  min-height: 0;
  border: 1px solid var(--color-border);
  border-radius: var(--radius-sm);
  background: var(--color-card);
  padding: 1.25rem;
  overflow: hidden;
}
.title-row {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-end;
  justify-content: space-between;
  flex-shrink: 0;
  gap: 0.75rem;
  margin-bottom: 0.75rem;
}
h2 {
  margin: 0;
  font-size: 1.05rem;
  font-weight: 650;
}
.controls {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-end;
  gap: 0.5rem;
}
.field {
  display: flex;
  flex-direction: column;
  gap: 0.25rem;
  font-size: 0.75rem;
  color: var(--color-muted);
}
.field .input {
  width: auto;
  min-width: 8rem;
}
.muted {
  flex-shrink: 0;
  color: var(--color-muted);
  font-size: 0.875rem;
}
.error {
  flex-shrink: 0;
  margin: 0 0 0.75rem;
  color: var(--color-danger);
  font-size: 0.875rem;
}
.log-window {
  flex: 1;
  margin: 0;
  min-height: 0;
  overflow: auto;
  padding: 0.75rem;
  border: 1px solid var(--color-border);
  border-radius: 8px;
  background: var(--color-bg);
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 0.75rem;
  line-height: 1.45;
  white-space: pre-wrap;
  word-break: break-word;
}
</style>
