<template>
  <div>
    <header-bar showMenu showLogo>
      <title />
    </header-bar>

    <div v-if="layoutStore.loading">
      <h2 class="message delayed" style="padding-top: 3em !important">
        <div class="spinner">
          <div class="bounce1"></div>
          <div class="bounce2"></div>
          <div class="bounce3"></div>
        </div>
        <span>{{ t("files.loading") }}</span>
      </h2>
    </div>

    <div v-else-if="error">
      <div v-if="error.status === 401">
        <div class="card floating" id="password" style="z-index: 9999999">
          <div v-if="attemptedPasswordLogin" class="share__wrong__password">
            {{ t("login.wrongCredentials") }}
          </div>
          <div class="card-title">
            <h2>{{ t("login.password") }}</h2>
          </div>
          <div class="card-content">
            <input
              v-focus
              class="input input--block"
              type="password"
              :placeholder="t('login.password')"
              v-model="password"
              @keyup.enter="fetchInfo"
            />
          </div>
          <div class="card-action">
            <button class="button button--flat" @click="fetchInfo">
              {{ t("buttons.submit") }}
            </button>
          </div>
        </div>
        <div class="overlay" />
      </div>
      <errors v-else :errorCode="error.status" />
    </div>

    <div v-else-if="info" class="drop">
      <div class="card floating drop__card">
        <div class="card-title">
          <h2>{{ t("drop.title") }}</h2>
        </div>

        <div class="card-content">
          <p class="drop__folder">
            <i class="material-icons">folder</i>
            <strong>{{ info.name }}</strong>
          </p>
          <p class="drop__hint">{{ t("drop.hint") }}</p>

          <ul class="drop__rules">
            <li>{{ t("drop.noListing") }}</li>
            <li>{{ t("drop.noOverwrite") }}</li>
            <li v-if="info.maxFileSize > 0">
              {{ t("drop.maxSize", { size: filesize(info.maxFileSize) }) }}
            </li>
            <li v-if="info.allowExtensions.length > 0">
              {{
                t("drop.allowedExtensions", {
                  exts: info.allowExtensions.join(", "),
                })
              }}
            </li>
            <li v-if="info.expire > 0">
              {{
                t("drop.expires", {
                  date: dayjs(info.expire * 1000).format("LLL"),
                })
              }}
            </li>
          </ul>

          <div
            class="drop__zone"
            :class="{ 'drop__zone--active': dragging }"
            @dragover.prevent="dragging = true"
            @dragleave.prevent="dragging = false"
            @drop.prevent="onDrop"
          >
            <i class="material-icons">cloud_upload</i>
            <p>{{ t("drop.dragOr") }}</p>
            <label class="button button--flat button--blue">
              {{ t("drop.chooseFiles") }}
              <input
                ref="fileInput"
                type="file"
                multiple
                :accept="acceptAttr"
                hidden
                @change="onPick"
              />
            </label>
          </div>

          <ul v-if="results.length > 0" class="drop__results">
            <li
              v-for="(r, i) in results"
              :key="i"
              :class="`drop__result--${r.state}`"
            >
              <i class="material-icons">{{ stateIcon(r.state) }}</i>
              <span class="drop__result-name">{{ r.name }}</span>
              <span v-if="r.state === 'uploading'" class="drop__progress">
                {{ percent(r) }}%
              </span>
              <span v-else class="drop__result-message">{{ message(r) }}</span>
            </li>
          </ul>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { useRoute } from "vue-router";
import { useI18n } from "vue-i18n";
import dayjs from "dayjs";
import { drop as api } from "@/api";
import { filesize } from "@/utils";
import { StatusError } from "@/api/utils";
import HeaderBar from "@/components/header/HeaderBar.vue";
import Errors from "@/views/Errors.vue";
import { useLayoutStore } from "@/stores/layout";

type ResultState = "uploading" | "done" | "conflict" | "rejected" | "error";

interface UploadResult {
  name: string;
  state: ResultState;
  loaded: number;
  total: number;
  status?: number;
}

const { t } = useI18n({});
const route = useRoute();
const layoutStore = useLayoutStore();

const hash = ref<string>(
  Array.isArray(route.params.path)
    ? route.params.path[0]
    : (route.params.path as string)
);
const info = ref<DropInfo | null>(null);
const error = ref<StatusError | null>(null);
const password = ref("");
const attemptedPasswordLogin = ref(false);
const dragging = ref(false);
const fileInput = ref<HTMLInputElement | null>(null);
const results = ref<UploadResult[]>([]);

const acceptAttr = computed(() =>
  info.value && info.value.allowExtensions.length > 0
    ? info.value.allowExtensions.join(",")
    : undefined
);

const fetchInfo = async () => {
  layoutStore.loading = true;
  error.value = null;
  if (password.value !== "") attemptedPasswordLogin.value = true;
  try {
    info.value = await api.info(hash.value, password.value);
  } catch (err) {
    error.value =
      err instanceof StatusError ? err : new StatusError(String(err));
  } finally {
    layoutStore.loading = false;
  }
};

const percent = (r: UploadResult) =>
  r.total > 0 ? Math.min(100, Math.round((r.loaded / r.total) * 100)) : 0;

const stateIcon = (state: ResultState) =>
  ({
    uploading: "cloud_sync",
    done: "check_circle",
    conflict: "warning",
    rejected: "block",
    error: "error",
  })[state];

const message = (r: UploadResult) => {
  switch (r.state) {
    case "done":
      return t("drop.resultDone");
    case "conflict":
      return t("drop.resultConflict");
    case "rejected":
      return r.status === 413
        ? t("drop.resultTooLarge")
        : t("drop.resultRejected");
    default:
      return t("drop.resultError");
  }
};

// Client-side mirrors of the server checks, so obviously invalid files fail
// fast without a round trip. The server remains the real enforcement point.
const preValidate = (file: File): number | null => {
  const link = info.value;
  if (!link) return null;
  if (link.maxFileSize > 0 && file.size > link.maxFileSize) return 413;
  if (link.allowExtensions.length > 0) {
    const lower = file.name.toLowerCase();
    const ok = link.allowExtensions.some((ext) => lower.endsWith(ext));
    if (!ok) return 400;
  }
  return null;
};

const uploadOne = async (file: File) => {
  const result: UploadResult = {
    name: file.name,
    state: "uploading",
    loaded: 0,
    total: file.size,
  };
  results.value.push(result);

  const pre = preValidate(file);
  if (pre !== null) {
    result.state = "rejected";
    result.status = pre;
    return;
  }

  try {
    await api.upload(hash.value, file, {
      password: password.value,
      onProgress: (loaded, total) => {
        result.loaded = loaded;
        result.total = total;
      },
    });
    result.state = "done";
  } catch (err) {
    const status = err instanceof Error ? Number(err.message) : NaN;
    result.status = status;
    if (status === 409) result.state = "conflict";
    else if (status === 400 || status === 413) result.state = "rejected";
    else result.state = "error";
  }
};

const onPick = async (event: Event) => {
  const input = event.target as HTMLInputElement;
  if (!input.files) return;
  await queue(Array.from(input.files));
  input.value = "";
};

const onDrop = async (event: DragEvent) => {
  dragging.value = false;
  if (!event.dataTransfer) return;
  await queue(Array.from(event.dataTransfer.files));
};

// Sequential uploads keep per-file progress readable and avoid hammering the
// drop endpoint with parallel same-name races the server would reject anyway.
const queue = async (files: File[]) => {
  for (const file of files) {
    await uploadOne(file);
  }
};

onMounted(fetchInfo);
</script>

<style scoped>
.drop {
  display: flex;
  justify-content: center;
  padding: 2em 1em;
}

.drop__card {
  max-width: 42em;
  width: 100%;
}

.drop__folder {
  display: flex;
  align-items: center;
  gap: 0.5em;
}

.drop__hint {
  margin-top: 0.5em;
}

.drop__rules {
  margin: 1em 0;
  padding-left: 1.2em;
  line-height: 1.6;
}

.drop__zone {
  border: 2px dashed var(--border, #ccc);
  border-radius: 0.5em;
  padding: 2em 1em;
  text-align: center;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 0.5em;
  transition:
    border-color 0.15s ease,
    background 0.15s ease;
}

.drop__zone--active {
  border-color: var(--primary, #1976d2);
  background: rgba(25, 118, 210, 0.05);
}

.drop__zone .material-icons {
  font-size: 3em;
}

.drop__results {
  margin-top: 1em;
  list-style: none;
  padding: 0;
}

.drop__results li {
  display: flex;
  align-items: center;
  gap: 0.5em;
  padding: 0.4em 0;
  border-bottom: 1px solid var(--border, #eee);
}

.drop__result-name {
  flex: 1;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.drop__result--done .material-icons {
  color: #2e7d32;
}

.drop__result--conflict .material-icons,
.drop__result--rejected .material-icons {
  color: #ed6c02;
}

.drop__result--error .material-icons {
  color: #d32f2f;
}
</style>
