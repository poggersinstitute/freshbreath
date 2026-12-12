<script setup lang="ts">
// One window on the desk. It warps out of a point (its icon) when `open`
// turns true and warps back into it when `open` turns false, so whoever owns
// it just flips the flag. Drag it by the title bar; click it to raise it.
//
// Three looks: `doc` is the notes window, `app` is the chrome around a
// simulation, `note` is a sticky note with a strip of tape for a handle.
// With `static` it gives up on positions and just sits in the page flow
// (phones), still with its chrome on.
import { computed, nextTick, onMounted, reactive, ref, watch } from 'vue'
import { raise } from './kit'

const props = withDefaults(defineProps<{
  open: boolean
  title?: string
  icon?: string
  kind?: 'doc' | 'app' | 'note'
  x?: number
  y?: number
  w?: number
  maxH?: number
  static?: boolean
  tilt?: number
  from?: () => { x: number, y: number } | null
}>(), { kind: 'doc', x: 0, y: 0, w: 600, tilt: 0 })

const emit = defineEmits<{ close: [] }>()

const el = ref<HTMLElement>()
const body = ref<HTMLElement>()
const shown = ref(props.open)
const z = ref(raise())
const pos = reactive({ x: props.x, y: props.y })
let anim: Animation | null = null
let token = 0

// Laid out again whenever the owner's layout changes (or the window reopens).
watch(() => [props.x, props.y], () => { pos.x = props.x; pos.y = props.y })

const style = computed(() => props.static
  ? { zIndex: z.value, '--tilt': props.tilt + 'deg' }
  : {
      left: pos.x + 'px',
      top: pos.y + 'px',
      width: props.w + 'px',
      maxHeight: props.maxH ? props.maxH + 'px' : undefined,
      zIndex: z.value,
      '--tilt': props.tilt + 'deg'
    })

const reduced = () => typeof matchMedia !== 'undefined' && matchMedia('(prefers-reduced-motion: reduce)').matches

// The warp: squeezed to a speck at the icon, stretched wide on the way out
// (a genie on a sugar rush), a little overshoot, then settled.
function frames(): Keyframe[] {
  const box = el.value!
  const origin = !props.static && props.from?.()
  const tilt = `rotate(${props.tilt}deg)`
  if (!origin) {
    return [
      { transform: `translateY(14px) scale(.94) ${tilt}`, opacity: 0, filter: 'blur(4px)' },
      { transform: `${tilt}`, opacity: 1, filter: 'blur(0)' }
    ]
  }
  const dx = origin.x - pos.x
  const dy = origin.y - pos.y
  const w = box.offsetWidth || 1
  const sx = 46 / w
  return [
    { offset: 0, transform: `translate(${dx}px, ${dy}px) scale(${sx}, ${sx * .5}) skewX(-14deg)`, opacity: 0, filter: 'blur(6px) brightness(1.8) saturate(1.6)' },
    { offset: .35, transform: `translate(${dx * .45}px, ${dy * .3}px) scale(.62, .22) skewX(8deg)`, opacity: 1, filter: 'blur(2px) brightness(1.3) saturate(1.3)' },
    { offset: .7, transform: `translate(0, 0) scale(1.03, .96) ${tilt}`, opacity: 1, filter: 'blur(0) brightness(1)' },
    { offset: 1, transform: tilt, opacity: 1, filter: 'none' }
  ]
}

async function warpIn() {
  const mine = ++token
  anim?.cancel()
  shown.value = true
  z.value = raise()
  await nextTick()
  if (mine !== token || !el.value || reduced()) return
  anim = el.value.animate(frames(), { duration: 560, easing: 'cubic-bezier(.2, .8, .25, 1)' })
}

async function warpOut() {
  const mine = ++token
  anim?.cancel()
  if (el.value && shown.value && !reduced()) {
    anim = el.value.animate(frames().reverse().map((f, i, all) => ({ ...f, offset: 'offset' in f ? 1 - (f.offset as number) : i / (all.length - 1) })), {
      duration: 340, easing: 'cubic-bezier(.6, 0, .8, .4)', fill: 'forwards'
    })
    try { await anim.finished } catch { /* cancelled by a newer move */ }
  }
  if (mine !== token) return
  anim?.cancel()
  shown.value = false
}

watch(() => props.open, (v) => (v ? warpIn() : warpOut()))
onMounted(() => { if (props.open) warpIn() })

function focus() { z.value = raise() }

// ---- Dragging ---------------------------------------------------------------
function dragStart(e: PointerEvent) {
  if (props.static || e.button !== 0 || (e.target as HTMLElement).closest('button, a, input')) return
  // No text selection while dragging: it would autoscroll the window's insides.
  e.preventDefault()
  const start = { x: e.clientX, y: e.clientY, px: pos.x, py: pos.y }
  const bar = e.currentTarget as HTMLElement
  const desk = el.value!.closest('.desk') as HTMLElement | null
  bar.setPointerCapture(e.pointerId)
  el.value!.classList.add('dragging')
  const move = (m: PointerEvent) => {
    const maxX = (desk?.clientWidth ?? innerWidth) - 80
    const maxY = (desk?.clientHeight ?? innerHeight) - 40
    pos.x = Math.min(maxX, Math.max(80 - (el.value!.offsetWidth), start.px + m.clientX - start.x))
    pos.y = Math.min(maxY, Math.max(0, start.py + m.clientY - start.y))
  }
  const up = () => {
    bar.removeEventListener('pointermove', move)
    bar.removeEventListener('pointerup', up)
    bar.removeEventListener('pointercancel', up)
    el.value?.classList.remove('dragging')
  }
  bar.addEventListener('pointermove', move)
  bar.addEventListener('pointerup', up)
  bar.addEventListener('pointercancel', up)
}

defineExpose({ body, focus })
</script>

<template>
  <section
    v-show="shown"
    ref="el"
    class="win"
    :class="['win-' + kind, { static }]"
    :style="style"
    :aria-label="title"
    @pointerdown="focus"
  >
    <header v-if="kind === 'note'" class="win-tape" @pointerdown="dragStart" />
    <header v-else class="win-bar" @pointerdown="dragStart">
      <span class="win-lights">
        <button class="light close" aria-label="Close window" title="Close" @click.stop="emit('close')" />
        <i class="light min" /><i class="light max" />
      </span>
      <span class="win-title"><span v-if="icon" class="win-ic">{{ icon }}</span>{{ title }}</span>
    </header>
    <div ref="body" class="win-body"><slot /></div>
    <footer v-if="$slots.foot" class="win-foot"><slot name="foot" /></footer>
  </section>
</template>
