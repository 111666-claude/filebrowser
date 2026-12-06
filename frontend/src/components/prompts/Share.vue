<template>
  <div class="card floating" id="share">
    <div class="card-title">
      <h2>{{ $t("buttons.share") }}</h2>
    </div>

    <template v-if="listing">
      <div class="card-content">
        <table>
          <tr>
            <th>#</th>
            <th>{{ $t("settings.shareDuration") }}</th>
            <th v-if="canManageRecipients">{{ $t("prompts.shareRecipients") }}</th>
            <th></th>
            <th></th>
            <th></th>
          </tr>

          <tr v-for="link in links" :key="link.hash">
            <td>{{ link.hash }}</td>
            <td>
              <template v-if="link.expire !== 0">{{
                humanTime(link.expire)
              }}</template>
              <template v-else>{{ $t("permanent") }}</template>
            </td>
            <td v-if="canManageRecipients" class="small recipients-cell">
              <template v-if="link.recipientRestricted">
                <span class="recipients-summary" :title="recipientNames(link).join(', ')">
                  <i class="material-icons recipients-icon">group</i>
                  {{ link.recipients.length }}
                  <span class="recipients-names">{{ recipientNames(link).join(", ") }}</span>
                </span>
              </template>
              <template v-else>
                <span class="recipients-open">{{ $t("prompts.shareRecipientsNone") }}</span>
              </template>
              <button
                class="action"
                @click="toggleEditRecipients(link)"
                :aria-label="$t('prompts.shareRecipientsEdit')"
                :title="$t('prompts.shareRecipientsEdit')"
              >
                <i class="material-icons">manage_accounts</i>
              </button>
            </td>
            <td class="small">
              <button
                class="action"
                :aria-label="$t('buttons.copyToClipboard')"
                :title="$t('buttons.copyToClipboard')"
                @click="copyToClipboard(buildLink(link))"
              >
                <i class="material-icons">content_paste</i>
              </button>
            </td>
            <td class="small">
              <button
                class="action"
                :aria-label="$t('buttons.copyDownloadLinkToClipboard')"
                :title="$t('buttons.copyDownloadLinkToClipboard')"
                :disabled="!!link.hasPassword"
                @click="copyToClipboard(buildDownloadLink(link))"
              >
                <i class="material-icons">content_paste_go</i>
              </button>
            </td>
            <td class="small">
              <button
                class="action"
                @click="deleteLink($event, link)"
                :aria-label="$t('buttons.delete')"
                :title="$t('buttons.delete')"
              >
                <i class="material-icons">delete</i>
              </button>
            </td>
          </tr>
        </table>
      </div>

      <div v-if="editingLink" class="card-content recipients-editor">
        <p class="recipients-editor-title">
          {{ $t("prompts.shareRecipientsEdit") }} — {{ editingLink.hash }}
        </p>
        <div class="recipients-list">
          <label
            v-for="user in users"
            :key="user.id"
            class="recipient-option"
            :class="{ 'recipient-option--disabled': user.disabled }"
          >
            <input
              type="checkbox"
              :value="user.id"
              :disabled="user.disabled"
              v-model="editRecipients"
            />
            <span>{{ user.username }}</span>
            <span v-if="user.disabled" class="recipient-deactivated">
              ({{ $t("prompts.shareRecipientsDeactivated") }})
            </span>
          </label>
        </div>
        <p v-if="editRecipients.length === 0" class="recipients-empty-hint">
          {{ $t("prompts.shareRecipientsEmpty") }}
        </p>
        <div class="card-action">
          <button
            class="button button--flat button--grey"
            @click="cancelEditRecipients"
            :aria-label="$t('buttons.cancel')"
          >
            {{ $t("buttons.cancel") }}
          </button>
          <button
            class="button button--flat button--grey"
            @click="clearRecipients(editingLink)"
            :title="$t('prompts.shareRecipientsClear')"
          >
            {{ $t("prompts.shareRecipientsClear") }}
          </button>
          <button
            class="button button--flat button--blue"
            @click="saveRecipients(editingLink)"
            :aria-label="$t('prompts.shareRecipientsSave')"
          >
            {{ $t("prompts.shareRecipientsSave") }}
          </button>
        </div>
      </div>

      <div class="card-action">
        <button
          class="button button--flat button--grey"
          @click="closeHovers"
          :aria-label="$t('buttons.close')"
          :title="$t('buttons.close')"
          tabindex="2"
        >
          {{ $t("buttons.close") }}
        </button>
        <button
          id="focus-prompt"
          class="button button--flat button--blue"
          @click="() => switchListing()"
          :aria-label="$t('buttons.new')"
          :title="$t('buttons.new')"
          tabindex="1"
        >
          {{ $t("buttons.new") }}
        </button>
      </div>
    </template>

    <template v-else>
      <div class="card-content">
        <p>{{ $t("settings.shareDuration") }}</p>
        <div class="input-group input">
          <vue-number-input
            center
            controls
            size="small"
            :max="2147483647"
            :min="0"
            @keyup.enter="submit"
            v-model="time"
            tabindex="1"
          />
          <select
            class="right"
            v-model="unit"
            :aria-label="$t('time.unit')"
            tabindex="2"
          >
            <option value="seconds">{{ $t("time.seconds") }}</option>
            <option value="minutes">{{ $t("time.minutes") }}</option>
            <option value="hours">{{ $t("time.hours") }}</option>
            <option value="days">{{ $t("time.days") }}</option>
          </select>
        </div>
        <p>{{ $t("prompts.optionalPassword") }}</p>
        <input
          class="input input--block"
          type="password"
          v-model.trim="password"
          tabindex="3"
        />
        <template v-if="canManageRecipients">
          <p class="recipients-label">{{ $t("prompts.shareRecipients") }}</p>
          <div class="recipients-list recipients-list--create">
            <label
              v-for="user in users"
              :key="user.id"
              class="recipient-option"
              :class="{ 'recipient-option--disabled': user.disabled }"
            >
              <input
                type="checkbox"
                :value="user.id"
                :disabled="user.disabled"
                v-model="selectedRecipients"
                tabindex="4"
              />
              <span>{{ user.username }}</span>
              <span v-if="user.disabled" class="recipient-deactivated">
                ({{ $t("prompts.shareRecipientsDeactivated") }})
              </span>
            </label>
          </div>
          <p class="recipients-hint">{{ $t("prompts.shareRecipientsHint") }}</p>
        </template>
      </div>

      <div class="card-action">
        <button
          class="button button--flat button--grey"
          @click="() => switchListing()"
          :aria-label="$t('buttons.cancel')"
          :title="$t('buttons.cancel')"
          tabindex="5"
        >
          {{ $t("buttons.cancel") }}
        </button>
        <button
          id="focus-prompt"
          class="button button--flat button--blue"
          @click="submit"
          :aria-label="$t('buttons.share')"
          :title="$t('buttons.share')"
          tabindex="4"
        >
          {{ $t("buttons.share") }}
        </button>
      </div>
    </template>
  </div>
</template>

<script>
import { mapActions, mapState } from "pinia";
import { useFileStore } from "@/stores/file";
import { useAuthStore } from "@/stores/auth";
import * as api from "@/api/index";
import dayjs from "dayjs";
import { useLayoutStore } from "@/stores/layout";
import { copy } from "@/utils/clipboard";

export default {
  name: "share",
  data: function () {
    return {
      time: 0,
      unit: "hours",
      links: [],
      clip: null,
      password: "",
      listing: true,
      // Recipient allow-list support (admin only; the users endpoint is
      // admin-gated on the backend).
      isAdmin: false,
      users: [],
      selectedRecipients: [],
      editingHash: "",
      editRecipients: [],
    };
  },
  inject: ["$showError", "$showSuccess"],
  computed: {
    ...mapState(useFileStore, [
      "req",
      "selected",
      "selectedCount",
      "isListing",
    ]),
    canManageRecipients() {
      return this.isAdmin && this.users.length > 0;
    },
    editingLink() {
      return this.links.find((link) => link.hash === this.editingHash) || null;
    },
    url() {
      if (!this.isListing) {
        return this.$route.path;
      }

      if (this.selectedCount === 0 || this.selectedCount > 1) {
        // This shouldn't happen.
        return;
      }

      return this.req.items[this.selected[0]].url;
    },
  },
  async beforeMount() {
    const authStore = useAuthStore();
    this.isAdmin = !!authStore.user?.perm?.admin;

    try {
      const links = await api.share.get(this.url);
      this.links = links;
      this.sort();

      if (this.links.length == 0) {
        this.listing = false;
      }
    } catch (e) {
      this.$showError(e);
    }

    if (this.isAdmin) {
      this.loadUsers();
    }
  },
  methods: {
    ...mapActions(useLayoutStore, ["closeHovers"]),
    async loadUsers() {
      try {
        this.users = await api.users.getAll();
      } catch (e) {
        // Non-admin or a restricted deployment: the recipient picker stays
        // hidden and share creation keeps working as before.
        this.users = [];
      }
    },
    recipientNames(link) {
      const ids = link.recipients || [];
      return ids.map((id) => {
        const user = this.users.find((u) => u.id === id);
        return user ? user.username : `#${id}`;
      });
    },
    toggleEditRecipients(link) {
      if (this.editingHash === link.hash) {
        this.cancelEditRecipients();
        return;
      }
      this.editingHash = link.hash;
      this.editRecipients = [...(link.recipients || [])];
    },
    cancelEditRecipients() {
      this.editingHash = "";
      this.editRecipients = [];
    },
    async saveRecipients(link) {
      if (this.editRecipients.length === 0) {
        this.$showError(this.$t("prompts.shareRecipientsSelectOne"));
        return;
      }
      try {
        const updated = await api.share.updateRecipients(
          link.hash,
          [...this.editRecipients]
        );
        this.applyShareUpdate(updated);
        this.cancelEditRecipients();
        this.$showSuccess(this.$t("prompts.shareRecipientsUpdated"));
      } catch (e) {
        this.$showError(e);
      }
    },
    async clearRecipients(link) {
      try {
        const updated = await api.share.updateRecipients(link.hash, null);
        this.applyShareUpdate(updated);
        this.cancelEditRecipients();
        this.$showSuccess(this.$t("prompts.shareRecipientsUpdated"));
      } catch (e) {
        this.$showError(e);
      }
    },
    applyShareUpdate(updated) {
      const idx = this.links.findIndex((l) => l.hash === updated.hash);
      if (idx >= 0) {
        this.links.splice(idx, 1, updated);
      }
    },
    copyToClipboard: function (text) {
      copy({ text }).then(
        () => {
          // clipboard successfully set
          this.$showSuccess(this.$t("success.linkCopied"));
        },
        () => {
          // clipboard write failed
          copy({ text }, { permission: true }).then(
            () => {
              // clipboard successfully set
              this.$showSuccess(this.$t("success.linkCopied"));
            },
            (e) => {
              // clipboard write failed
              this.$showError(e);
            }
          );
        }
      );
    },
    submit: async function () {
      try {
        let res = null;
        const recipients =
          this.canManageRecipients && this.selectedRecipients.length > 0
            ? [...this.selectedRecipients]
            : undefined;

        if (!this.time) {
          res = await api.share.create(this.url, this.password, "", "hours", recipients);
        } else {
          res = await api.share.create(
            this.url,
            this.password,
            this.time,
            this.unit,
            recipients
          );
        }

        this.links.push(res);
        this.sort();

        this.time = 0;
        this.unit = "hours";
        this.password = "";
        this.selectedRecipients = [];

        this.listing = true;
      } catch (e) {
        this.$showError(e);
      }
    },
    deleteLink: async function (event, link) {
      event.preventDefault();
      try {
        await api.share.remove(link.hash);
        this.links = this.links.filter((item) => item.hash !== link.hash);

        if (this.links.length == 0) {
          this.listing = false;
        }
      } catch (e) {
        this.$showError(e);
      }
    },
    humanTime(time) {
      return dayjs(time * 1000).fromNow();
    },
    buildLink(share) {
      return api.share.getShareURL(share);
    },
    buildDownloadLink(share) {
      return api.pub.getDownloadURL(
        {
          hash: share.hash,
          path: "",
        },
        true
      );
    },
    sort() {
      this.links = this.links.sort((a, b) => {
        if (a.expire === 0) return -1;
        if (b.expire === 0) return 1;
        return new Date(a.expire) - new Date(b.expire);
      });
    },
    switchListing() {
      if (this.links.length == 0 && !this.listing) {
        this.closeHovers();
      }

      this.listing = !this.listing;
    },
  },
};
</script>

<style scoped>
.recipients-cell {
  max-width: 220px;
}

.recipients-summary {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  max-width: 150px;
  vertical-align: middle;
}

.recipients-icon {
  font-size: 18px;
}

.recipients-names {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.recipients-open {
  color: var(--grey, #888);
  font-size: 0.85em;
}

.recipients-label {
  margin-top: 12px;
  margin-bottom: 6px;
}

.recipients-hint,
.recipients-empty-hint {
  margin-top: 6px;
  font-size: 0.82em;
  color: var(--grey, #888);
  line-height: 1.4;
}

.recipients-editor-title {
  margin-bottom: 8px;
  word-break: break-all;
}

.recipients-list {
  display: flex;
  flex-direction: column;
  gap: 4px;
  max-height: 180px;
  overflow-y: auto;
  border: 1px solid var(--border-color, rgba(128, 128, 128, 0.3));
  border-radius: 4px;
  padding: 8px;
}

.recipients-list--create {
  max-height: 160px;
}

.recipient-option {
  display: flex;
  align-items: center;
  gap: 8px;
  cursor: pointer;
  font-size: 0.92em;
}

.recipient-option--disabled {
  opacity: 0.55;
  cursor: not-allowed;
}

.recipient-deactivated {
  color: #c0392b;
  font-size: 0.9em;
}

.recipients-editor .card-action {
  flex-wrap: wrap;
  gap: 8px;
}
</style>
