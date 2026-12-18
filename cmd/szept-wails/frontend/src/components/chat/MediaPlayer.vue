<script setup lang="ts">
import { onMounted, reactive, ref, watch } from "vue";
import type { Msg } from "@/api/types";
import { clock, humanSize } from "@/lib/format";
import { mediaURL } from "@/lib/frames";
import Icon from "@/components/base/Icon.vue";
import { saveFile } from "@/store/messages";
import { volume } from "./volume";

// Audio and video in a message. WebKitGTK's own controls only mute and leave
// <audio> on a spinner forever, so the bar is ours.
const props = defineProps<{ m: Msg; kind: "audio" | "video" }>();
const media = ref<HTMLMediaElement>();
const box = ref<HTMLElement>();
const st = reactive({ paused: true, cur: 0, dur: 0, muted: false });
// Playback is the webview's (GStreamer / WebView2): a codec it lacks shows as
// a black frame at 0:00, or sound over black. Say so instead.
const err = ref("");
const codes: Record<number, string> = { 2: "błąd odczytu", 3: "nie da się zdekodować", 4: "nieobsługiwany format lub kodek" };
function onError() {
  const e = media.value?.error;
  err.value = `Nie da się odtworzyć: ${(e && codes[e.code]) || "nieznany błąd"}${e?.message ? ` (${e.message})` : ""}`;
}
function onMeta() {
  sync();
  const v = media.value as HTMLVideoElement;
  if (props.kind === "video" && v.videoWidth === 0) err.value = "Brak obrazu: odtwarzacz nie ma kodeka wideo tego pliku (np. HEVC)";
}

function sync() {
  const el = media.value!;
  Object.assign(st, { paused: el.paused, cur: el.currentTime, dur: el.duration, muted: el.muted || !el.volume });
}
onMounted(() => {
  media.value!.volume = volume.value;
  mediaURL(props.m.blob!).then((u) => { if (media.value) media.value.src = u; }).catch(() => {});
});
// one volume for every player, remembered across restarts
watch(volume, (v) => { if (media.value) { media.value.volume = v; media.value.muted = false; } });

const toggle = () => { const el = media.value!; el.paused ? el.play().catch(() => {}) : el.pause(); };
const seek = (e: Event) => {
  const el = media.value!, v = +(e.target as HTMLInputElement).value;
  if (el.duration > 0) el.currentTime = (v / 1000) * el.duration;
};
const setVol = (e: Event) => { volume.value = +(e.target as HTMLInputElement).value; };
const full = () => (document.fullscreenElement ? document.exitFullscreen() : box.value!.requestFullscreen());
const pos = () => (st.dur > 0 && isFinite(st.dur) ? (st.cur / st.dur) * 1000 : 0);
</script>

<template>
  <div ref="box" :class="kind === 'video' ? 'video' : 'file audio'">
    <span v-if="kind === 'audio'" class="nm"><b>{{ m.file }}</b><span>{{ humanSize(m.size) }}</span></span>
    <component :is="kind" ref="media" preload="metadata"
      @timeupdate="sync" @durationchange="sync" @loadedmetadata="onMeta" @error="onError" @play="sync" @pause="sync" @ended="sync" @volumechange="sync"
      @click="kind === 'video' && toggle()" />
    <div v-if="err" class="mb-err">{{ err }} · <button @click="saveFile(m)">zapisz plik</button></div>
    <div class="mbar">
      <button class="mb-play" title="Odtwórz" @click="toggle"><Icon :name="st.paused ? 'play' : 'pause'" /></button>
      <span class="mb-cur">{{ clock(st.cur) }}</span>
      <input class="slider mb-seek" type="range" min="0" max="1000" :value="pos()" @input="seek">
      <span class="mb-dur">{{ clock(st.dur) }}</span>
      <span class="mb-v">
        <button class="mb-mute" title="Wycisz" @click="media!.muted = !media!.muted"><Icon :name="st.muted ? 'deaf' : 'volume'" /></button>
        <input class="slider mb-vol" type="range" min="0" max="1" step="0.02" :value="st.muted ? 0 : volume" title="Głośność" @input="setVol">
      </span>
      <button v-if="kind === 'video'" class="mb-full" title="Pełny ekran" @click="full"><Icon name="expand" /></button>
    </div>
  </div>
</template>
