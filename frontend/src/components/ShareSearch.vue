<template>
  <div class="share-search share__box" role="search">
    <form class="share-search__form" @submit.prevent="submit">
      <i class="material-icons share-search__icon" aria-hidden="true">search</i>
      <input
        ref="inputEl"
        v-model.trim="prompt"
        type="text"
        class="input share-search__input"
        :placeholder="t('shareSearch.placeholder')"
        :aria-label="t('shareSearch.search')"
        @keydown.esc="reset"
      />
      <button
        type="submit"
        class="button button--flat share-search__submit"
        :disabled="ongoing || prompt === ''"
        :aria-label="t('buttons.search')"
        :title="t('buttons.search')"
      >
        <i v-if="ongoing" class="material-icons spin" aria-hidden="true"
          >autorenew</i
        >
        <i v-else class="material-icons" aria-hidden="true">search</i>
      </button>
      <button
        v-if="report || errorText"
        type="button"
        class="action share-search__clear"
        :aria-label="t('buttons.clear')"
        :title="t('buttons.clear')"
        @click="reset"
      >
        <i class="material-icons" aria-hidden="true">close</i>
      </button>
    </form>

    <div
      v-if="errorText"
      class="share-search__notice share-search__notice--error"
      role="alert"
    >
      {{ errorText }}
    </div>

    <template v-else-if="report">
      <div class="share-search__meta">
        <span>{{
          t("shareSearch.resultsCount", { count: report.count })
        }}</span>
        <span v-if="report.truncated" class="share-search__truncated">
          {{ t("shareSearch.truncated", { limit: report.hitLimit }) }}
        </span>
      </div>

      <ul v-if="report.items.length > 0" class="share-search__results">
        <li v-for="hit in report.items" :key="hit.path">
          <router-link :to="shareResultURL(hash, hit)" @click="onOpen">
            <i class="material-icons" aria-hidden="true">{{
              hit.dir ? "folder" : hit.isSymlink ? "link" : "insert_drive_file"
            }}</i>
            <span class="share-search__path">./{{ hit.path }}</span>
            <span v-if="hit.isSymlink" class="share-search__badge">
              {{ t("shareSearch.symlink") }}
            </span>
          </router-link>
        </li>
      </ul>

      <div v-else-if="!ongoing" class="share-search__empty">
        <i class="material-icons" aria-hidden="true">sentiment_dissatisfied</i>
        <span>{{ t("shareSearch.noResults") }}</span>
      </div>
    </template>
  </div>
</template>

<script setup lang="ts">
import { onBeforeUnmount, ref } from "vue";
import { useI18n } from "vue-i18n";
import {
  searchShare,
  shareResultURL,
  type ShareSearchReport,
} from "@/api/shareSearch";
import { StatusError } from "@/api/utils";

const props = defineProps<{
  hash: string;
  password: string;
  token: string;
}>();

// 401/404 mean the share's auth or existence changed server-side; let the
// Share view render its password wall / error page instead of showing a
// stale search box.
const emit = defineEmits<{
  (e: "failure", err: StatusError): void;
}>();

const { t } = useI18n();

const prompt = ref<string>("");
const ongoing = ref<boolean>(false);
const report = ref<ShareSearchReport | null>(null);
const errorText = ref<string>("");
const inputEl = ref<HTMLInputElement | null>(null);
let controller: AbortController | null = null;

const reset = () => {
  controller?.abort();
  controller = null;
  ongoing.value = false;
  report.value = null;
  errorText.value = "";
  inputEl.value?.focus();
};

// The router-link performs the navigation; drop the result panel so the
// newly opened share directory/file is the visible content.
const onOpen = () => {
  report.value = null;
  errorText.value = "";
};

const submit = async () => {
  const query = prompt.value.trim();
  if (query === "" || ongoing.value) {
    return;
  }

  controller?.abort();
  controller = new AbortController();
  ongoing.value = true;
  errorText.value = "";

  try {
    report.value = await searchShare(props.hash, query, {
      password: props.password,
      token: props.token,
      signal: controller.signal,
    });
  } catch (err) {
    if (err instanceof StatusError && err.is_canceled) {
      return;
    }
    report.value = null;
    if (
      err instanceof StatusError &&
      (err.status === 401 || err.status === 404)
    ) {
      emit("failure", err);
      return;
    }
    errorText.value =
      err instanceof Error && err.message
        ? err.message
        : t("shareSearch.failed");
  } finally {
    ongoing.value = false;
  }
};

onBeforeUnmount(() => {
  controller?.abort();
});
</script>

<style scoped>
.share-search {
  flex: 0 0 100%;
  width: 100%;
  /* The global .share__box gives 5px margins all around; for a full-width
     flex row those horizontal margins would overflow the container, so keep
     only vertical spacing. */
  margin: 5px 0;
  padding: 0.8em 1em;
  text-align: left;
}

.share-search__form {
  display: flex;
  align-items: center;
  gap: 0.5em;
}

.share-search__icon {
  color: var(--textPrimary);
  flex: 0 0 auto;
}

.share-search__input {
  flex: 1 1 auto;
  min-width: 0;
}

.share-search__submit {
  flex: 0 0 auto;
  padding: 0.4em 0.8em;
}

.share-search__submit:disabled {
  opacity: 0.5;
  cursor: default;
}

.share-search__clear {
  flex: 0 0 auto;
  cursor: pointer;
}

.share-search__notice {
  margin-top: 0.6em;
  padding: 0.5em 0.8em;
  border-radius: 0.2em;
  font-size: 0.95em;
}

.share-search__notice--error {
  background: var(--input-red);
  color: var(--icon-red);
}

.share-search__meta {
  display: flex;
  flex-wrap: wrap;
  gap: 0.4em 1em;
  justify-content: space-between;
  margin: 0.8em 0 0.4em;
  color: var(--textPrimary);
  font-size: 0.9em;
}

.share-search__truncated {
  color: var(--icon-orange);
}

.share-search__results {
  list-style: none;
  margin: 0;
  padding: 0;
  max-height: 22em;
  overflow-y: auto;
  border-top: 1px solid var(--borderPrimary);
}

.share-search__results li {
  border-bottom: 1px solid var(--borderPrimary);
}

.share-search__results a {
  display: flex;
  align-items: center;
  gap: 0.6em;
  padding: 0.55em 0.4em;
  color: var(--textSecondary);
  text-decoration: none;
}

.share-search__results a:hover {
  background: var(--hover);
}

.share-search__results .material-icons {
  color: var(--icon-blue);
  font-size: 1.3em;
  flex: 0 0 auto;
}

.share-search__path {
  flex: 1 1 auto;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  direction: ltr;
  text-align: left;
}

.share-search__badge {
  flex: 0 0 auto;
  font-size: 0.75em;
  padding: 0.1em 0.5em;
  border-radius: 1em;
  border: 1px solid var(--borderSecondary);
  color: var(--textPrimary);
}

.share-search__empty {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 0.5em;
  padding: 1.2em 0;
  color: var(--textPrimary);
}

.share-search__empty .material-icons {
  font-size: 1.8em;
}
</style>
