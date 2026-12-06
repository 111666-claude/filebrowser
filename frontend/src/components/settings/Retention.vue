<template>
  <div class="retention">
    <h3>{{ t("settings.retention") }}</h3>
    <p class="small">{{ t("settings.retentionHelp") }}</p>

    <form class="retention-form" @submit.prevent="placeLock">
      <p>
        <label for="retention-user">{{ t("settings.retentionUserID") }}</label>
        <vue-number-input
          id="retention-user"
          controls
          :min="1"
          v-model.number="form.userID"
        />
      </p>
      <p>
        <label for="retention-path">{{
          t("settings.retentionPath")
        }}</label>
        <input
          id="retention-path"
          class="input input--block"
          type="text"
          placeholder="/quarterly/2026"
          v-model="form.path"
        />
      </p>
      <p>
        <label for="retention-expiry">{{
          t("settings.retentionExpiry")
        }}</label>
        <input
          id="retention-expiry"
          class="input input--block"
          type="datetime-local"
          v-model="form.expiresAt"
        />
        <span class="small">{{ t("settings.retentionUntilReleased") }}</span>
      </p>
      <p>
        <label for="retention-reason">{{
          t("settings.retentionReason")
        }}</label>
        <input
          id="retention-reason"
          class="input input--block"
          type="text"
          v-model="form.reason"
        />
      </p>
      <input
        class="button button--flat"
        type="submit"
        :value="t('settings.retentionLock')"
      />
    </form>

    <h4>{{ t("settings.retentionActiveLocks") }}</h4>
    <p v-if="state.locks.length === 0" class="small">
      {{ t("settings.retentionNoLocks") }}
    </p>
    <table v-else class="retention-table">
      <thead>
        <tr>
          <th>{{ t("settings.retentionUserID") }}</th>
          <th>{{ t("settings.retentionPath") }}</th>
          <th>{{ t("settings.retentionExpiry") }}</th>
          <th></th>
        </tr>
      </thead>
      <tbody>
        <tr v-for="lock in state.locks" :key="lock.id">
          <td>{{ lock.userID }}</td>
          <td>{{ lock.path }}</td>
          <td>
            {{
              lock.expiresAt
                ? new Date(lock.expiresAt).toLocaleString()
                : t("settings.retentionUntilReleased")
            }}
          </td>
          <td>
            <button
              class="button button--flat"
              type="button"
              @click="releaseLock(lock.id)"
            >
              {{ t("settings.retentionRelease") }}
            </button>
          </td>
        </tr>
      </tbody>
    </table>

    <h4>{{ t("settings.retentionAuditTrail") }}</h4>
    <p v-if="state.events.length === 0" class="small">
      {{ t("settings.retentionNoEvents") }}
    </p>
    <table v-else class="retention-table">
      <thead>
        <tr>
          <th>{{ t("settings.retentionExpiry") }}</th>
          <th>{{ t("settings.retentionUserID") }}</th>
          <th>{{ t("settings.retentionPath") }}</th>
          <th></th>
        </tr>
      </thead>
      <tbody>
        <tr v-for="(event, i) in state.events" :key="i">
          <td>{{ new Date(event.time).toLocaleString() }}</td>
          <td>{{ event.userID }}</td>
          <td>{{ event.path }}</td>
          <td>
            {{ event.action }}
            <span v-if="event.early" class="small"
              >({{ t("settings.retentionEarlyRelease") }})</span
            >
            <span v-if="event.reason" class="small">— {{ event.reason }}</span>
          </td>
        </tr>
      </tbody>
    </table>
  </div>
</template>

<script setup lang="ts">
import * as retention from "@/api/retention";
import { StatusError } from "@/api/utils";
import { inject, onMounted, reactive, ref } from "vue";
import { useI18n } from "vue-i18n";

const { t } = useI18n();
const $showError = inject<IToastError>("$showError")!;
const $showSuccess = inject<IToastSuccess>("$showSuccess")!;

const state = ref<retention.RetentionState>({ locks: [], events: [] });
const form = reactive({
  userID: 1,
  path: "",
  expiresAt: "",
  reason: "",
});

const reload = async () => {
  try {
    state.value = await retention.get();
  } catch (e) {
    $showError(e as StatusError);
  }
};

// datetime-local reports local wall time without an offset; convert it to a
// UTC RFC 3339 value so the server stores an unambiguous expiry instant.
const expiresAtRFC3339 = (): string => {
  if (form.expiresAt === "") return "";
  return new Date(form.expiresAt).toISOString();
};

const placeLock = async () => {
  try {
    await retention.lock(
      form.userID,
      form.path,
      expiresAtRFC3339(),
      form.reason,
    );
    $showSuccess(t("settings.retentionLocked"));
    await reload();
  } catch (e) {
    $showError(e as StatusError);
  }
};

const releaseLock = async (id: string) => {
  try {
    await retention.release(id);
    $showSuccess(t("settings.retentionReleased"));
    await reload();
  } catch (e) {
    $showError(e as StatusError);
  }
};

onMounted(reload);
</script>
