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
            <th></th>
            <th></th>
            <th></th>
          </tr>

          <tr v-for="link in links" :key="link.hash">
            <td>
              {{ link.hash }}
              <span v-if="link.dropOnly" class="drop__badge">
                <i class="material-icons">upload_file</i>
                {{ $t("drop.option") }}
              </span>
            </td>
            <td>
              <template v-if="link.expire !== 0">{{
                humanTime(link.expire)
              }}</template>
              <template v-else>{{ $t("permanent") }}</template>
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
                v-if="!link.dropOnly"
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

        <template v-if="selectedIsDir">
          <label class="drop__toggle">
            <input type="checkbox" v-model="dropOnly" />
            <span>{{ $t("drop.option") }}</span>
          </label>
          <p class="drop__hint">{{ $t("drop.optionHint") }}</p>

          <template v-if="dropOnly">
            <p>{{ $t("drop.maxFileSize") }}</p>
            <vue-number-input
              class="input input--block"
              controls
              size="small"
              :max="9007199254740991"
              :min="0"
              v-model="maxFileSize"
            />
            <p>{{ $t("drop.allowExtensions") }}</p>
            <input
              class="input input--block"
              type="text"
              v-model="extensionsInput"
              :placeholder="'.pdf, .png'"
            />
          </template>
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
import * as api from "@/api/index";
import { createURL } from "@/api/utils";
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
      dropOnly: false,
      maxFileSize: 0,
      extensionsInput: "",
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
    selectedIsDir() {
      return (
        this.isListing &&
        this.selectedCount === 1 &&
        this.req.items[this.selected[0]]?.isDir
      );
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
  },
  methods: {
    ...mapActions(useLayoutStore, ["closeHovers"]),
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

        const dropOptions = this.dropOnly
          ? {
              dropOnly: true,
              maxFileSize: this.maxFileSize || 0,
              allowExtensions: this.parseExtensions(this.extensionsInput),
            }
          : {};

        if (!this.time) {
          res = await api.share.create(
            this.url,
            this.password,
            "",
            "hours",
            dropOptions
          );
        } else {
          res = await api.share.create(
            this.url,
            this.password,
            this.time,
            this.unit,
            dropOptions
          );
        }

        this.links.push(res);
        this.sort();

        this.time = 0;
        this.unit = "hours";
        this.password = "";
        this.dropOnly = false;
        this.maxFileSize = 0;
        this.extensionsInput = "";

        this.listing = true;
      } catch (e) {
        this.$showError(e);
      }
    },
    // Split the comma-separated suffix field into the normalized list the
    // backend stores: trimmed, lower-cased, each entry carrying its dot. Empty
    // input means "every suffix is allowed".
    parseExtensions(input) {
      return input
        .split(",")
        .map((ext) => ext.trim().toLowerCase())
        .filter(Boolean)
        .map((ext) => (ext.startsWith(".") ? ext : "." + ext));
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
      // A drop-off link opens the account-free upload page rather than the
      // read/download share page.
      if (share.dropOnly) {
        return createURL("drop/" + share.hash, {});
      }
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
.drop__toggle {
  display: flex;
  align-items: center;
  gap: 0.5em;
  margin-top: 1em;
  font-weight: 600;
}

.drop__hint {
  font-size: 0.85em;
  opacity: 0.8;
  margin: 0.3em 0 0;
}

.drop__badge {
  display: inline-flex;
  align-items: center;
  gap: 0.2em;
  margin-left: 0.5em;
  padding: 0.1em 0.5em;
  border-radius: 1em;
  background: rgba(25, 118, 210, 0.12);
  font-size: 0.8em;
  font-weight: 600;
  white-space: nowrap;
}

.drop__badge .material-icons {
  font-size: 1em;
}
</style>
