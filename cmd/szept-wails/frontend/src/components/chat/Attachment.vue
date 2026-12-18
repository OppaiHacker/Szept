<script setup lang="ts">
import { computed } from "vue";
import type { Msg } from "@/api/types";
import { humanSize } from "@/lib/format";
import { isSaved, saveGif, unsaveGif } from "@/lib/gifs";
import { fetchFile, saveFile } from "@/store/messages";
import { openLightbox } from "@/ui/lightbox";
import { toast } from "@/ui/toast";
import Icon from "@/components/base/Icon.vue";
import MediaPlayer from "./MediaPlayer.vue";

// A file in a message: a player for audio and video, the picture for images,
// otherwise a tile that fetches or saves it.
const props = defineProps<{ m: Msg }>();
const av = computed(() => {
  const t = props.m.mime || "";
  return t.startsWith("video/") ? "video" : t.startsWith("audio/") || t === "application/ogg" ? "audio" : "";
});
const state = computed(() => props.m.have || props.m.getting ? humanSize(props.m.size)
  : `${humanSize(props.m.size)} · kliknij, aby pobrać`);
// Transfer line under the file. The receiver keeps bytes only after their
// sha256 matched the signed event; the sender hears back "blobok" from each
// recipient once that check passed on their side.
const xfer = computed(() => {
  const m = props.m, p = m.prog || 0;
  if (p > 0 && p < 100) return { p, text: `${m.have ? "wysyłanie" : "pobieranie"} ${p}%` };
  if (m.mine && m.got) return { ok: true, text: m.got > 1 ? `dotarło w całości do ${m.got} osób` : "dotarło w całości" };
  if (!m.mine && m.have) return { ok: true, text: "zweryfikowano, plik jest kompletny" };
  return null;
});

function star() {
  const on = !isSaved(props.m.blob);
  if (on) saveGif(props.m.blob!, props.m.file); else unsaveGif(props.m.blob!);
  toast(on ? "GIF zapisany" : "Usunięto z zapisanych GIF-ów", "ok");
}
</script>

<template>
  <MediaPlayer v-if="av && m.have" :m="m" :kind="av" />
  <span v-else-if="m.mime?.startsWith('image/') && m.src" class="attach" :class="{ pending: !m.have }">
    <img :src="m.src" :alt="m.file" loading="lazy" @click="openLightbox(m.src!)">
    <button v-if="m.mime === 'image/gif' && m.have" class="gif-star" :class="{ on: isSaved(m.blob) }" title="Zapisz GIF" @click="star">
      <Icon name="star" />
    </button>
  </span>
  <button v-else class="file" @click="m.have ? saveFile(m) : fetchFile(m)">
    <span class="ico"><Icon :name="m.have ? 'save' : 'file'" /></span>
    <span class="nm"><b>{{ m.file }}</b><span>{{ state }}</span></span>
  </button>
  <span v-if="xfer" class="xfer" :title="xfer.ok ? 'Suma SHA-256 zgadza się z podpisaną wiadomością' : undefined">
    <svg v-if="!xfer.ok" class="ring" viewBox="0 0 20 20" aria-hidden="true">
      <circle cx="10" cy="10" r="8" pathLength="100" />
      <circle cx="10" cy="10" r="8" pathLength="100" class="done" :style="{ strokeDasharray: `${xfer.p} 100` }" />
    </svg>
    <Icon v-else name="checks" />
    <span>{{ xfer.text }}</span>
  </span>
</template>
