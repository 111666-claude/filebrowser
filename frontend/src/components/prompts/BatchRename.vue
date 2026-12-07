<template>
  <div class="card floating batch-rename-card">
    <div class="card-title">
      <h2>{{ t("prompts.batchRenameTitle") }}</h2>
    </div>

    <div class="card-content">
      <p class="batch-rename-intro">
        {{ t("prompts.batchRenameMessage", { count: rows.length }) }}
      </p>

      <div
        v-if="globalIssues.length > 0"
        class="batch-rename-banner batch-rename-banner--error"
      >
        <i class="material-icons">error</i>
        <span>{{ issueText(globalIssues[0]) }}</span>
      </div>
      <div
        v-else-if="commitRejected"
        class="batch-rename-banner batch-rename-banner--error"
      >
        <i class="material-icons">error</i>
        <span>{{ t("prompts.batchRenameRejected") }}</span>
      </div>
      <div
        v-else-if="previewPlan && previewPlan.ready && !dirty"
        class="batch-rename-banner batch-rename-banner--ok"
      >
        <i class="material-icons">check_circle</i>
        <span>{{
          t("prompts.batchRenamePreviewReady", {
            count: previewPlan.actionable,
          })
        }}</span>
      </div>
      <div
        v-else-if="dirty"
        class="batch-rename-banner batch-rename-banner--warn"
      >
        <i class="material-icons">warning</i>
        <span>{{ t("prompts.batchRenameStale") }}</span>
      </div>

      <div class="batch-rename-rows" role="list">
        <div
          v-for="(row, index) in rows"
          :key="row.from"
          class="batch-rename-row"
          :class="{ 'batch-rename-row--blocked': rowIssues(index).length > 0 }"
          role="listitem"
        >
          <div class="batch-rename-row-head">
            <i class="material-icons batch-rename-row-icon">description</i>
            <span class="batch-rename-old-name" :title="row.oldName">{{
              row.oldName
            }}</span>
            <i class="material-icons batch-rename-arrow">arrow_right_alt</i>
            <input
              :id="index === 0 ? 'focus-prompt' : undefined"
              v-model="row.newName"
              class="input input--block batch-rename-input"
              type="text"
              :aria-label="
                t('prompts.batchRenameNewName', { name: row.oldName })
              "
              @input="markDirty"
              @keyup.enter="runPreview"
            />
            <span
              v-if="previewState(index) === 'unchanged'"
              class="batch-rename-badge batch-rename-badge--muted"
            >
              {{ t("prompts.batchRenameUnchanged") }}
            </span>
            <span
              v-else-if="previewState(index) === 'ready'"
              class="batch-rename-badge batch-rename-badge--ok"
              :title="t('prompts.batchRenameReady')"
            >
              <i class="material-icons">check</i>
            </span>
          </div>
          <div v-if="rowIssues(index).length > 0" class="batch-rename-issues">
            <p
              v-for="(issue, i) in rowIssues(index)"
              :key="i"
              class="batch-rename-issue"
            >
              <i class="material-icons">error_outline</i>
              <span>{{ issueText(issue) }}</span>
            </p>
          </div>
        </div>
      </div>
    </div>

    <div class="card-action batch-rename-actions">
      <button
        class="button button--flat button--grey"
        @click="cancel"
        :aria-label="t('buttons.cancel')"
        :title="t('buttons.cancel')"
        :disabled="committing || previewing"
      >
        {{ t("buttons.cancel") }}
      </button>
      <button
        class="button button--flat button--grey"
        @click="runPreview"
        :disabled="previewing || committing || !hasEditedNames"
        :aria-label="t('prompts.batchRenamePreview')"
        :title="t('prompts.batchRenamePreview')"
      >
        <i v-if="previewing" class="material-icons spin">autorenew</i>
        <i v-else class="material-icons">visibility</i>
        {{ t("prompts.batchRenamePreview") }}
      </button>
      <button
        id="batch-rename-confirm"
        class="button button--flat"
        @click="confirm"
        :disabled="!canConfirm"
        :aria-label="t('prompts.batchRenameConfirm')"
        :title="t('prompts.batchRenameConfirm')"
      >
        <i v-if="committing" class="material-icons spin">autorenew</i>
        <i v-else class="material-icons">drive_file_rename_outline</i>
        {{ t("prompts.batchRenameConfirm") }}
      </button>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, inject, ref } from "vue";
import { useI18n } from "vue-i18n";
import { useFileStore } from "@/stores/file";
import { useLayoutStore } from "@/stores/layout";
import {
  commitBatchRename,
  previewBatchRename,
  type BatchRenameIssue,
  type BatchRenamePlan,
} from "@/api/batchRename";

interface BatchRow {
  from: string;
  oldName: string;
  newName: string;
}

const { t } = useI18n();
const fileStore = useFileStore();
const layoutStore = useLayoutStore();
const $showError = inject<IToastError>("$showError")!;
const $showSuccess = inject<(message: string) => void>("$showSuccess");

// Capture the selection the moment the prompt opens. The prompt is mounted
// fresh on every opening (Prompts.vue keys the modal by the current prompt).
const rows = ref<BatchRow[]>(
  (fileStore.selected || [])
    .map((index) => fileStore.req?.items[index])
    .filter((item): item is ResourceItem => !!item && !item.isDir)
    .map((item) => ({
      from: item.path,
      oldName: item.name,
      newName: item.name,
    }))
);

const previewPlan = ref<BatchRenamePlan | null>(null);
const previewing = ref(false);
const committing = ref(false);
const dirty = ref(false);
const commitRejected = ref(false);

const globalIssues = computed<BatchRenameIssue[]>(
  () => previewPlan.value?.issues ?? []
);

const hasEditedNames = computed(() =>
  rows.value.some((row) => row.newName.trim() !== row.oldName)
);

const canConfirm = computed(
  () =>
    !!previewPlan.value?.ready &&
    !dirty.value &&
    !previewing.value &&
    !committing.value &&
    rows.value.length > 0
);

function virtualDir(virtualPath: string): string {
  const idx = virtualPath.lastIndexOf("/");
  if (idx <= 0) return "/";
  return virtualPath.slice(0, idx);
}

function targetOf(row: BatchRow): string {
  const name = row.newName.trim();
  const dir = virtualDir(row.from);
  return dir === "/" ? `/${name}` : `${dir}/${name}`;
}

function currentRequest() {
  return {
    dir: rows.value.length > 0 ? virtualDir(rows.value[0].from) : "/",
    items: rows.value.map((row) => ({ from: row.from, to: targetOf(row) })),
  };
}

function planRow(index: number) {
  return previewPlan.value?.rows.find((r) => r.index === index) ?? null;
}

function previewState(index: number): string {
  return planRow(index)?.state ?? "";
}

function rowIssues(index: number): BatchRenameIssue[] {
  return planRow(index)?.issues ?? [];
}

function issueText(issue: BatchRenameIssue): string {
  const key = `prompts.batchRenameIssues.${issue.code}`;
  const translated = t(key);
  return translated === key ? issue.message : translated;
}

function markDirty() {
  dirty.value = true;
  commitRejected.value = false;
}

function showError(e: unknown) {
  $showError(e instanceof Error ? e : String(e));
}

async function runPreview() {
  if (previewing.value || committing.value) return;
  previewing.value = true;
  commitRejected.value = false;
  try {
    const plan = await previewBatchRename(currentRequest());
    previewPlan.value = plan;
    dirty.value = false;
  } catch (e) {
    showError(e);
  } finally {
    previewing.value = false;
  }
}

async function confirm() {
  if (!canConfirm.value || !previewPlan.value) return;
  // Submit exactly the plan the user previewed, including the identities the
  // server returned; the commit endpoint re-validates and re-checks them.
  const request = {
    dir: previewPlan.value.dir,
    items: previewPlan.value.rows.map((row) => ({
      from: row.from,
      to: row.to,
      identity: row.identity ?? null,
    })),
  };

  committing.value = true;
  try {
    const outcome = await commitBatchRename(request);
    if (!outcome.ok) {
      // The server re-validated at commit and found the plan no longer
      // executable (e.g. an external rename). Show the fresh issues.
      previewPlan.value = outcome.plan;
      dirty.value = false;
      commitRejected.value = true;
      return;
    }

    const finalRow = outcome.result.rows.find((row) => row.state === "renamed");
    if (finalRow) {
      fileStore.preselect = finalRow.to;
    }
    fileStore.reload = true;
    $showSuccess?.(
      t("prompts.batchRenameDone", { count: outcome.result.renamed })
    );
    layoutStore.closeHovers();
  } catch (e) {
    showError(e);
  } finally {
    committing.value = false;
  }
}

function cancel() {
  layoutStore.closeHovers();
}
</script>

<style scoped>
.card.batch-rename-card {
  max-width: min(46rem, 94vw);
  width: 94%;
}

.batch-rename-intro {
  margin: 0 0 0.75rem;
  color: var(--textPrimary);
  font-size: 0.9rem;
}

.batch-rename-banner {
  display: flex;
  align-items: flex-start;
  gap: 0.5rem;
  padding: 0.6rem 0.75rem;
  border-radius: 0.25rem;
  margin-bottom: 0.75rem;
  font-size: 0.85rem;
  line-height: 1.35;
}

.batch-rename-banner .material-icons {
  font-size: 1.1rem;
  line-height: 1.35;
}

.batch-rename-banner--ok {
  background-color: var(--input-green, #2e7d32);
  color: #fff;
}

.batch-rename-banner--warn {
  background-color: var(--icon-orange, #ef6c00);
  color: #fff;
}

.batch-rename-banner--error {
  background-color: var(--icon-red, #c62828);
  color: #fff;
}

.batch-rename-rows {
  max-height: 52vh;
  overflow-y: auto;
  border: 1px solid var(--divider, rgba(128, 128, 128, 0.25));
  border-radius: 0.25rem;
}

.batch-rename-row {
  padding: 0.55rem 0.75rem;
  border-bottom: 1px solid var(--divider, rgba(128, 128, 128, 0.2));
}

.batch-rename-row:last-child {
  border-bottom: none;
}

.batch-rename-row--blocked {
  background-color: rgba(198, 40, 40, 0.08);
}

.batch-rename-row-head {
  display: flex;
  align-items: center;
  gap: 0.5rem;
}

.batch-rename-row-icon {
  font-size: 1.2rem;
  color: var(--textSecondary);
  flex: none;
}

.batch-rename-old-name {
  flex: 0 1 12rem;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--textPrimary);
  font-size: 0.85rem;
  direction: ltr;
  text-align: left;
}

.batch-rename-arrow {
  font-size: 1.1rem;
  color: var(--textSecondary);
  flex: none;
}

.batch-rename-input {
  flex: 1 1 auto;
  min-width: 8rem;
}

.batch-rename-badge {
  display: inline-flex;
  align-items: center;
  gap: 0.15rem;
  flex: none;
  font-size: 0.72rem;
  line-height: 1;
  border-radius: 0.75rem;
  padding: 0.2rem 0.5rem;
  white-space: nowrap;
}

.batch-rename-badge .material-icons {
  font-size: 0.9rem;
}

.batch-rename-badge--ok {
  background-color: var(--input-green, #2e7d32);
  color: #fff;
}

.batch-rename-badge--muted {
  background-color: rgba(128, 128, 128, 0.3);
  color: var(--textPrimary);
}

.batch-rename-issues {
  margin-top: 0.4rem;
  padding-left: 1.7rem;
}

.batch-rename-issue {
  display: flex;
  align-items: flex-start;
  gap: 0.35rem;
  margin: 0.15rem 0;
  color: var(--icon-red, #c62828);
  font-size: 0.8rem;
  line-height: 1.35;
}

.batch-rename-issue .material-icons {
  font-size: 1rem;
  line-height: 1.35;
  flex: none;
}

.batch-rename-actions {
  display: flex;
  justify-content: flex-end;
  flex-wrap: wrap;
  gap: 0.5rem;
}

.batch-rename-actions .button {
  display: inline-flex;
  align-items: center;
  gap: 0.35rem;
}

.batch-rename-actions .material-icons {
  font-size: 1.1rem;
}

.spin {
  animation: spin 1s linear infinite;
}

@keyframes spin {
  from {
    transform: rotate(0deg);
  }
  to {
    transform: rotate(360deg);
  }
}

@media (max-width: 600px) {
  .batch-rename-row-head {
    flex-wrap: wrap;
  }

  .batch-rename-old-name {
    flex-basis: 100%;
  }

  .batch-rename-input {
    flex-basis: calc(100% - 2.5rem);
  }
}
</style>
