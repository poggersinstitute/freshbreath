<script setup lang="ts">
// One section of an episode, as windows on the desk. The markdown config has
// already sorted the section into slots: the prose (default), any simulation
// (app) and any "Think of it like…" (sticky). Here they become windows:
//
//   wide desk   notes window on the left, the sim in its own window beside
//               it, and the sticky note stuck to the wallpaper if there's
//               room left over (otherwise it rides inside the notes window)
//   otherwise   one window with everything poured in, top to bottom
//
// The windows stay mounted while closed (just hidden), so a half-played sim
// is still half-played when you come back to it.
import { computed, inject, nextTick, provide, ref, useSlots, watch } from 'vue'
import { BEAT, DESK, PLAY } from './kit'
import DeskWindow from './DeskWindow.vue'

const props = defineProps<{ index: number, title?: string }>()
provide(BEAT, props.index)
const play = inject(PLAY)!
const desk = inject(DESK)!
const slots = useSlots()

const hasApp = !!slots.app
const hasSticky = !!slots.sticky
const open = computed(() => play.current.value === props.index)
const narrow = computed(() => desk.mode === 'narrow')
const split = computed(() => hasApp && desk.mode === 'wide')

const clamp = (lo: number, v: number, hi: number) => Math.max(lo, Math.min(v, hi))

const geo = computed(() => {
  const { left: L, top: T, usable: U, h, bottom } = desk
  const maxH = Math.max(240, h - T - bottom)
  if (split.value) {
    // Side by side with a gap, never overlapping: the notes window's footer
    // holds the Next button, and it mustn't end up under the sim.
    const nW = Math.round(clamp(400, U * .44, 580))
    const aW = Math.round(Math.min(800, U - nW - 18))
    return {
      notes: { x: L, y: T, w: nW, maxH },
      app: { x: L + nW + 18, y: T + 30, w: aW, maxH: maxH - 30 },
      sticky: null
    }
  }
  const nW = Math.round(Math.min(hasApp ? 780 : 640, U))
  const room = U - nW
  const sticky = hasSticky && desk.mode === 'wide' && room >= 270
    ? { x: L + nW + 30, y: T + 64, w: Math.min(260, room - 30) }
    : null
  return { notes: { x: L, y: T, w: nW, maxH }, app: null, sticky }
})

const from = () => desk.iconAt(props.index)

// The title bar reads like a file name, so it doesn't just echo the heading.
const fileName = computed(() => (props.title || 'notes').toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '') + '.md')

// The sim's own heading ("Try it: …") becomes the app window's title.
const appWin = ref<InstanceType<typeof DeskWindow>>()
const appTitle = ref('Try it')
watch(appWin, async (w) => {
  await nextTick()
  const b = w?.body?.querySelector('.sim-head > b')
  if (b?.textContent) appTitle.value = b.textContent.trim()
})

const last = computed(() => props.index >= play.count.value - 1)
const nextLabel = computed(() => {
  const i = props.index
  if (play.needs[i] && !play.passed[i]) return 'Skip ahead'
  const t = play.titles.value[i + 1]
  return t ? 'Next: ' + t : 'Next'
})
</script>

<template>
  <div class="beat" :data-beat="index">
    <DeskWindow
      :open="open"
      kind="doc"
      icon="📄"
      :title="fileName"
      v-bind="geo.notes"
      :static="narrow"
      :from="from"
      @close="play.close()"
    >
      <slot />
      <div v-if="hasApp && !split" class="inline-app"><slot name="app" /></div>
      <div v-if="hasSticky && !geo.sticky" class="sticky-inline"><slot name="sticky" /></div>
      <template #foot>
        <button class="btn ghost small" :disabled="index === 0" @click="play.open(index - 1)">← Back</button>
        <span class="count">{{ index + 1 }} / {{ play.count.value }}</span>
        <button
          v-if="!last"
          class="btn small"
          :class="{ quiet: play.needs[index] && !play.passed[index], pulse: play.passed[index] }"
          @click="play.open(index + 1)"
        >{{ nextLabel }} →</button>
        <button v-else class="btn small finish-btn" @click="play.finish($event)">
          {{ play.nextChapter.value ? 'Next desktop: ' + play.nextChapter.value : 'Finish 🎉' }} →
        </button>
      </template>
    </DeskWindow>

    <DeskWindow
      v-if="split && geo.app"
      ref="appWin"
      :open="open"
      kind="app"
      icon="🕹️"
      :title="appTitle"
      v-bind="geo.app"
      :from="from"
      @close="play.close()"
    >
      <slot name="app" />
    </DeskWindow>

    <DeskWindow
      v-if="geo.sticky"
      :open="open"
      kind="note"
      :tilt="2.5"
      v-bind="geo.sticky"
      :from="from"
      @close="play.close()"
    >
      <slot name="sticky" />
    </DeskWindow>
  </div>
</template>
