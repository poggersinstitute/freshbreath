<script setup lang="ts">
// The whole site shell: the sidebar on the left, and a desktop on the right.
//
// Every page is a desktop with its own wallpaper, lined up in a row like
// virtual desktops: home, the episodes, the advanced ones, then reference.
// The ‹ › arrows on the desk edges (or the sidebar, or the arrow keys on a
// bare desk) slide along the row. Each episode section is an icon on its
// desktop; click one and its windows warp open. Finish a section and the next
// one opens; finish the last and you slide on to the next desktop.
//
// Links and the Jump search still land anywhere: a beat's anchor opens it.
import { computed, nextTick, onMounted, onUnmounted, provide, reactive, ref, watch } from 'vue'
import { useData, useRoute, useRouter, withBase } from 'vitepress'
import { data as pages } from './episodes.data'
import { store, loadStore, providePlay, resetProgress, toast, say, slugProblem, DESK, type Desk } from './kit'
import DeskWindow from './DeskWindow.vue'

type Page = typeof pages[number]

const { frontmatter, isDark, page, site } = useData()
const route = useRoute()
const router = useRouter()

const home = pages.find((p) => p.home)
const episodes = pages.filter((p) => p.episode)
const advanced = pages.filter((p) => p.advanced)
const references = pages.filter((p) => p.reference)
// Episodes and advanced lessons play as one run: finishing the last episode
// moves on to the first advanced one, and progress counts them all.
const course = [...episodes, ...advanced]
// The row of desktops, left to right.
const desktops = [...(home ? [home] : []), ...course, ...references]
const kicker = (p?: Page) =>
  !p ? '' : p.home ? 'Home' : p.episode ? `Episode ${p.episode}` : p.advanced ? `Advanced ${p.advanced}` : 'Reference'

// Page urls are base-free ("/hello"); browser paths carry the base
// ("/freshbreath/hello" on GitHub Pages), so strip it before comparing.
const normalize = (path: string) => {
  const base = site.value.base
  if (base !== '/' && path.startsWith(base)) path = '/' + path.slice(base.length)
  let p = path.replace(/\.html$/, '').replace(/\/index$/, '/')
  return p === '' ? '/' : p
}
const deskOf = (path: string) => desktops.findIndex((d) => normalize(d.url) === normalize(path))
const here = computed(() => pages.find((p) => normalize(p.url) === normalize(route.path)))
const isHome = computed(() => frontmatter.value.layout === 'home')
const deskIndex = computed(() => deskOf(route.path))
const beats = computed(() => (here.value && !here.value.home ? here.value.beats : []))
const count = computed(() => (frontmatter.value.beats === false ? 0 : beats.value.length))
const nextEpisode = computed(() => {
  const i = course.findIndex((e) => e === here.value)
  return i >= 0 ? course[i + 1] : undefined
})
const doneCount = computed(() => course.filter((e) => store.done[normalize(e.url)]).length)
const reduced = () => typeof matchMedia !== 'undefined' && matchMedia('(prefers-reduced-motion: reduce)').matches
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms))

// ---- The desk: how much room windows get ------------------------------------

const deskEl = ref<HTMLElement>()
const desk = reactive<Desk>({
  w: 1100, h: 800, left: 140, top: 28, bottom: 76, usable: 900, mode: 'wide',
  iconAt(i) {
    const root = deskEl.value
    const glyph = root?.querySelector(`[data-icon="${i}"] .glyph`)
    if (!root || !glyph) return null
    const a = root.getBoundingClientRect()
    const b = glyph.getBoundingClientRect()
    return { x: b.left - a.left + b.width / 2, y: b.top - a.top + b.height / 2 }
  }
})
provide(DESK, desk)

function measure() {
  const el = deskEl.value
  if (!el) return
  const narrow = innerWidth <= 860 || el.clientWidth < 640
  desk.w = el.clientWidth
  desk.h = el.clientHeight
  desk.usable = desk.w - desk.left - 64
  desk.mode = narrow ? 'narrow' : desk.usable >= 900 ? 'wide' : 'medium'
}

// ---- Wallpapers ------------------------------------------------------------
// One long strip, slid along by `wall`. Only the neighbours of where we are
// (and wherever we've been) actually load their picture; the rest wait as a
// flat colour, which is all you'd see of them mid-slide anyway.

const wall = ref(Math.max(0, deskIndex.value))
const loaded = reactive<Record<number, boolean>>({})
const sliding = ref(false)
watch(wall, (i, was) => {
  for (const j of [i - 1, i, i + 1]) loaded[j] = true
  if (was !== undefined && i !== was && !reduced()) {
    sliding.value = true
    setTimeout(() => (sliding.value = false), 820)
  }
}, { immediate: true })

// ---- Beats: which section's windows are open --------------------------------

const current = ref(-1)
const finished = ref(false)
const pageOpen = ref(true)
const welcomeOpen = ref(true)
let autoOpen = false

const play = providePlay({
  current,
  count,
  titles: computed(() => beats.value.map((b) => b.title)),
  nextChapter: computed(() => nextEpisode.value?.title),
  needs: reactive({}),
  passed: reactive({}),
  open: openBeat,
  close: closeBeat,
  finish
})

const anyOpen = computed(() => current.value >= 0 || finished.value || (!isHome.value && count.value === 0 && pageOpen.value))

function setHash(id = '') {
  history.replaceState(history.state, '', id ? '#' + id : location.pathname + location.search)
}

function openBeat(i: number) {
  if (i < 0 || i >= count.value) return
  finished.value = false
  current.value = i
  setHash(beats.value[i]?.id)
}

function closeBeat() {
  current.value = -1
  setHash()
}

// The first section you haven't opened yet, for the big Start button.
const seen = reactive<Record<string, boolean>>({})
watch(current, (i) => { if (i >= 0 && here.value) seen[here.value.url + i] = true })
// On a phone the windows sit below the icons, so bring the open one into view.
watch(current, (i) => {
  if (i >= 0 && desk.mode === 'narrow') nextTick(() => document.querySelector(`[data-beat="${i}"] .win`)?.scrollIntoView({ behavior: 'smooth', block: 'start' }))
})
const firstUnseen = computed(() => {
  const i = beats.value.findIndex((_, j) => !seen[here.value!.url + j])
  return i < 0 ? 0 : i
})

// Finishing the last section of an episode marks it done and slides on to
// the next desktop, where the first section opens by itself. The very last
// one stops for a celebration, since there's nowhere left to go.
function finish() {
  if (!here.value) return
  store.done[normalize(here.value.url)] = true
  const next = nextEpisode.value
  if (!next) {
    current.value = -1
    finished.value = true
    return
  }
  say(`✓ ${kicker(here.value)} done`)
  autoOpen = true
  router.go(withBase(next.url))
}

function followHash() {
  finished.value = false
  const id = decodeURIComponent(location.hash.slice(1))
  if (count.value === 0) {
    pageOpen.value = true
    welcomeOpen.value = true
    if (id) nextTick(() => document.getElementById(id)?.scrollIntoView({ block: 'start' }))
    return
  }
  let i = beats.value.findIndex((b) => b.id === id)
  if (i < 0 && id) {
    const beat = document.getElementById(id)?.closest('[data-beat]') as HTMLElement | null
    if (beat) i = Number(beat.dataset.beat)
  }
  if (i < 0 && autoOpen) i = 0
  autoOpen = false
  if (i < 0) { current.value = -1; return }
  current.value = i
  if (id) setTimeout(() => document.getElementById(id)?.scrollIntoView({ block: 'nearest' }), 600)
}

// ---- Sliding between desktops ------------------------------------------------
// Before the route changes, the wallpaper strip starts gliding and the icons
// and windows slide off the side; after it, the new desktop's slide in from
// the other side, landing as the wallpaper does.

const dir = ref(1)
const phase = ref<'' | 'leaving' | 'arriving'>('')

function goDesk(i: number) {
  const d = desktops[i]
  if (d) router.go(withBase(d.url))
}

let oldBefore: typeof router.onBeforeRouteChange
async function beforeRouteChange(to: string) {
  if (oldBefore && (await oldBefore(to)) === false) return false
  const target = deskOf(new URL(to, location.href).pathname)
  const from = deskIndex.value
  if (target < 0 || target === from) return
  dir.value = target > from ? 1 : -1
  wall.value = target
  if (reduced()) return
  phase.value = 'leaving'
  await sleep(300)
}

watch(() => route.path, (to, was) => {
  menuOpen.value = false
  current.value = -1
  for (const k in play.needs) delete play.needs[k]
  for (const k in play.passed) delete play.passed[k]
  const i = deskIndex.value
  if (i >= 0) {
    if (i !== wall.value) dir.value = i > wall.value ? 1 : -1
    wall.value = i
  }
  if (was && !reduced()) {
    phase.value = 'arriving'
    setTimeout(() => (phase.value = ''), 520)
  } else phase.value = ''
  // Let the slide land before anything warps open.
  setTimeout(followHash, autoOpen && !reduced() ? 480 : 0)
})

// ---- Jump search -----------------------------------------------------------

const jumpOpen = ref(false)
const query = ref('')
const picked = ref(0)
const jumpInput = ref<HTMLInputElement>()

const results = computed(() => {
  const words = query.value.toLowerCase().split(/\s+/).filter(Boolean)
  const all = pages.filter((p) => !p.home).flatMap((p) => [
    { url: p.url, label: p.title, where: kicker(p), icon: p.icon, hay: (p.title + ' ' + p.blurb + ' ' + p.short).toLowerCase(), weight: 3 },
    ...p.beats.map((b) => ({ url: p.url + '#' + b.id, label: b.title, where: p.title, icon: '↳', hay: (b.title + ' ' + b.title + ' ' + b.text).toLowerCase(), weight: 1 }))
  ])
  if (!words.length) return all.filter((r) => r.weight === 3)
  return all
    .map((r) => {
      if (!words.every((w) => r.hay.includes(w))) return null
      const inTitle = words.filter((w) => r.label.toLowerCase().includes(w)).length
      return { ...r, score: inTitle * 10 + r.weight }
    })
    .filter(Boolean)
    .sort((a: any, b: any) => b.score - a.score)
    .slice(0, 12) as any[]
})

function openJump() {
  jumpOpen.value = true
  query.value = ''
  picked.value = 0
  nextTick(() => jumpInput.value?.focus())
}

function go(url: string) {
  jumpOpen.value = false
  menuOpen.value = false
  const [path, hash] = url.split('#')
  if (normalize(path) === normalize(route.path)) {
    setHash(hash)
    followHash()
  } else {
    router.go(withBase(url))
  }
}

function onJumpKey(e: KeyboardEvent) {
  if (e.key === 'ArrowDown') { picked.value = Math.min(picked.value + 1, results.value.length - 1); e.preventDefault() }
  if (e.key === 'ArrowUp') { picked.value = Math.max(picked.value - 1, 0); e.preventDefault() }
  if (e.key === 'Enter' && results.value[picked.value]) go(results.value[picked.value].url)
  if (e.key === 'Escape') jumpOpen.value = false
}
watch(query, () => (picked.value = 0))

// ---- Keys, menu, setup, clock -------------------------------------------------

const menuOpen = ref(false)
const setupOpen = ref(false)

// Arrows step through sections while one is open, and between desktops on a
// bare desk. Escape closes whatever's open.
function onKey(e: KeyboardEvent) {
  const typing = (e.target as HTMLElement)?.closest?.('input, textarea, select, [contenteditable]')
  if ((e.key === 'k' && (e.metaKey || e.ctrlKey)) || (e.key === '/' && !typing)) {
    e.preventDefault()
    openJump()
    return
  }
  if (typing || jumpOpen.value || setupOpen.value || e.metaKey || e.ctrlKey || e.altKey) return
  const i = current.value
  if (e.key === 'Escape' && i >= 0) closeBeat()
  if (e.key === 'ArrowRight') i >= 0 ? (i < count.value - 1 && openBeat(i + 1)) : goDesk(deskIndex.value + 1)
  if (e.key === 'ArrowLeft') i >= 0 ? (i > 0 && openBeat(i - 1)) : goDesk(deskIndex.value - 1)
}

function reset() {
  if (confirm('Forget which episodes you finished?')) {
    resetProgress()
    say('Progress cleared')
  }
}

const clock = ref('')
let clockTimer: any
const tick = () => (clock.value = new Date().toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' }))

let ro: ResizeObserver | undefined
onMounted(() => {
  loadStore()
  window.addEventListener('keydown', onKey)
  window.addEventListener('hashchange', followHash)
  window.addEventListener('resize', measure)
  ro = new ResizeObserver(measure)
  if (deskEl.value) ro.observe(deskEl.value)
  measure()
  oldBefore = router.onBeforeRouteChange
  router.onBeforeRouteChange = beforeRouteChange
  tick()
  clockTimer = setInterval(tick, 15000)
  nextTick(followHash)
})
onUnmounted(() => {
  window.removeEventListener('keydown', onKey)
  window.removeEventListener('hashchange', followHash)
  window.removeEventListener('resize', measure)
  ro?.disconnect()
  router.onBeforeRouteChange = oldBefore
  clearInterval(clockTimer)
})

const slugIssue = computed(() => slugProblem(store.setup.slug))
const prevDesk = computed(() => desktops[deskIndex.value - 1])
const nextDesk = computed(() => desktops[deskIndex.value + 1])
const refGeo = computed(() => ({ x: desk.left, y: desk.top, w: Math.round(Math.min(1000, desk.usable)), maxH: desk.h - desk.top - desk.bottom }))
</script>

<template>
  <div class="topbar">
    <a class="brand" :href="withBase('/')"><img :src="withBase('/frbr-sm.png')" alt="Fresh Breath" width="204" height="72"></a>
    <div class="topbar-actions">
      <button class="chip" @click="openJump">Jump</button>
      <button class="chip" :aria-expanded="menuOpen" @click="menuOpen = !menuOpen">Menu</button>
    </div>
  </div>
  <div class="scrim" :class="{ show: menuOpen }" @click="menuOpen = false" />

  <div class="shell">
    <aside class="side" :class="{ open: menuOpen }" aria-label="Episodes">
      <a class="brand" :href="withBase('/')"><span>a guide to</span><img :src="withBase('/frbr-sm.png')" alt="Fresh Breath" width="204" height="72"></a>

      <div class="progress">
        <div class="bar" aria-hidden="true"><i :style="{ width: (doneCount / course.length) * 100 + '%' }" /></div>
        <span>{{ doneCount }}/{{ course.length }}</span>
      </div>

      <button class="jump-btn" @click="openJump">
        <span>Jump to anything…</span><kbd>/</kbd>
      </button>

      <nav class="navgroup">
        <h2>Episodes</h2>
        <ul class="nav">
          <li v-for="e in episodes" :key="e.url" :class="{ done: store.done[normalize(e.url)] }">
            <a :href="withBase(e.url)" :aria-current="here === e ? 'page' : undefined">
              <span class="dot">{{ store.done[normalize(e.url)] ? '✓' : e.episode }}</span>
              <span>{{ e.title }}</span>
            </a>
          </li>
        </ul>
      </nav>

      <nav v-if="advanced.length" class="navgroup">
        <h2>Advanced</h2>
        <ul class="nav">
          <li v-for="a in advanced" :key="a.url" :class="{ done: store.done[normalize(a.url)] }">
            <a :href="withBase(a.url)" :aria-current="here === a ? 'page' : undefined">
              <span class="dot">{{ store.done[normalize(a.url)] ? '✓' : a.advanced }}</span>
              <span>{{ a.title }}</span>
            </a>
          </li>
        </ul>
      </nav>

      <nav v-if="references.length" class="navgroup">
        <h2>Reference</h2>
        <ul class="nav">
          <li v-for="r in references" :key="r.url">
            <a :href="withBase(r.url)" :aria-current="here === r ? 'page' : undefined">
              <span class="dot">{{ r.icon }}</span><span>{{ r.title }}</span>
            </a>
          </li>
        </ul>
      </nav>

      <div class="side-foot">
        <button class="chip" @click="setupOpen = true">⚙ Your setup</button>
        <button class="chip" @click="isDark = !isDark">{{ isDark ? '☀ Light' : '☾ Dark' }}</button>
        <button class="chip" @click="reset">Reset</button>
        <a class="chip" href="https://github.com/jrecyclebin/freshbreath" target="_blank" rel="noopener">GitHub ↗</a>
      </div>
    </aside>

    <main ref="deskEl" class="desk" :class="[desk.mode, { home: isHome }]">
      <!-- The wallpaper strip -->
      <div class="wall-frame" :class="{ sliding }" aria-hidden="true">
        <div class="walls" :style="{ transform: `translateX(${-wall * 100}%)` }">
          <div
            v-for="(d, i) in desktops"
            :key="d.url"
            class="wall"
            :style="{ backgroundColor: d.wallcolor, backgroundImage: loaded[i] && d.wallpaper ? `url(${withBase(d.wallpaper)})` : undefined }"
          />
        </div>
      </div>

      <div class="desk-layer" :class="phase" :style="{ '--dir': dir }">
        <!-- Home: the chapters are the icons -->
        <template v-if="isHome">
          <nav class="icons chapters" aria-label="Desktops">
            <a
              v-for="(d, i) in desktops.slice(1)"
              :key="d.url"
              class="icon"
              :class="{ passed: store.done[normalize(d.url)] }"
              :href="withBase(d.url)"
            >
              <span class="glyph g-tile">{{ d.icon }}</span>
              <span class="label">{{ d.episode ?? (d.advanced ? 'A' + d.advanced : '') }}{{ d.episode || d.advanced ? '. ' : '' }}{{ d.title }}</span>
            </a>
          </nav>
          <div class="stage">
            <div class="hover-title hero">
              <p class="hero-word"><span>a guide to</span>FRESH<br>BREATH</p>
              <p class="lede">{{ frontmatter.tagline }}</p>
              <div class="hero-actions">
                <a class="btn big" :href="withBase(episodes[0]?.url || '/')">▶ Start episode 1</a>
                <button class="btn big ghost glassy" @click="openJump">Jump to anything <kbd>/</kbd></button>
              </div>
            </div>
            <DeskWindow :open="welcomeOpen" static kind="doc" icon="👋" title="Welcome.txt" @close="welcomeOpen = false">
              <Content class="content home-content" />
            </DeskWindow>
          </div>
        </template>

        <!-- An episode, or the reference -->
        <template v-else-if="here">
          <div class="hover-title" :class="{ away: anyOpen }">
            <div class="kicker">
              <span class="ep">{{ kicker(here) }}</span>
              <span v-if="here.minutes" class="mins">{{ here.minutes }} min</span>
              <span v-if="store.done[normalize(here.url)]" class="mins">✓ done</span>
            </div>
            <h1><span class="h-ic">{{ here.icon }}</span>{{ here.title }}</h1>
            <p v-if="here.short" class="short">{{ here.short }}</p>
            <div class="hover-actions">
              <button v-if="count" class="btn big" @click="openBeat(firstUnseen)">▶ Open “{{ beats[firstUnseen]?.title }}”</button>
              <button v-else class="btn big" @click="pageOpen = true">▶ Open {{ here.title }}</button>
            </div>
          </div>

          <nav class="icons" aria-label="Sections">
            <template v-if="count">
              <button
                v-for="(b, i) in beats"
                :key="b.id"
                class="icon"
                :data-icon="i"
                :class="{ on: current === i, passed: play.passed[i], seen: seen[here.url + i] }"
                @click="current === i ? closeBeat() : openBeat(i)"
              >
                <span class="glyph" :class="b.app ? 'g-app' : 'g-doc'"><em>{{ i + 1 }}</em></span>
                <span class="label">{{ b.title }}</span>
              </button>
            </template>
            <button v-else class="icon" data-icon="page" :class="{ on: pageOpen }" @click="pageOpen = !pageOpen">
              <span class="glyph g-tile">{{ here.icon }}</span>
              <span class="label">{{ here.title }}</span>
            </button>
          </nav>

          <Content v-if="count" class="content beats-layer" />
          <DeskWindow
            v-else
            :open="pageOpen"
            kind="doc"
            :icon="here.icon"
            :title="here.title"
            v-bind="refGeo"
            :static="desk.mode === 'narrow'"
            :from="() => desk.iconAt('page')"
            @close="pageOpen = false"
          >
            <Content class="content" />
          </DeskWindow>

          <DeskWindow
            v-if="finished"
            :open="finished"
            kind="doc"
            icon="🎉"
            title="That's the whole set!"
            :x="desk.left"
            :y="desk.top + 40"
            :w="Math.min(560, desk.usable)"
            :static="desk.mode === 'narrow'"
            @close="finished = false"
          >
            <div class="finish">
              <div class="confetti" aria-hidden="true"><i v-for="n in 18" :key="n" /></div>
              <b>You know Fresh Breath now.</b>
              <p>Every desktop stays here as reference: hit <kbd>/</kbd> to jump to anything.</p>
              <div class="finish-actions">
                <a class="btn" :href="withBase('/')">Back to the start</a>
                <button class="btn ghost" @click="openBeat(0)">Replay this one</button>
              </div>
            </div>
          </DeskWindow>
        </template>

        <!-- 404 -->
        <div v-else class="stage">
          <div class="hover-title hero">
            <p class="hero-word">404</p>
            <p class="lede">Nothing lives at this address. Try <button class="btn small" @click="openJump">Jump</button>.</p>
          </div>
          <Content v-if="!page.isNotFound" class="content" />
        </div>
      </div>

      <!-- Edges: slide to the neighbouring desktops -->
      <button v-if="prevDesk" class="edge prev" :aria-label="'Previous desktop: ' + prevDesk.title" @click="goDesk(deskIndex - 1)">
        <span class="chev">‹</span><span class="edge-tip"><small>{{ kicker(prevDesk) }}</small>{{ prevDesk.title }}</span>
      </button>
      <button v-if="nextDesk" class="edge next" :aria-label="'Next desktop: ' + nextDesk.title" @click="goDesk(deskIndex + 1)">
        <span class="chev">›</span><span class="edge-tip"><small>{{ kicker(nextDesk) }}</small>{{ nextDesk.title }}</span>
      </button>

      <!-- The tray: which desktop this is, and a clock -->
      <div class="tray">
        <div class="pager" role="group" aria-label="Desktops">
          <button
            v-for="(d, i) in desktops"
            :key="d.url"
            :class="{ on: i === deskIndex, done: store.done[normalize(d.url)] }"
            :title="kicker(d) + ' · ' + d.title"
            :aria-label="kicker(d) + ': ' + d.title"
            @click="goDesk(i)"
          />
          <span class="pager-label">{{ kicker(here) }}<template v-if="here && !here.home"> · {{ here.title }}</template></span>
        </div>
        <span v-if="clock" class="clock">{{ clock }}</span>
      </div>
    </main>
  </div>

  <!-- Jump search -->
  <div v-if="jumpOpen" class="modal-wrap" @click.self="jumpOpen = false">
    <div class="modal jump" role="dialog" aria-label="Jump to a topic">
      <input ref="jumpInput" v-model="query" type="search" placeholder="What do you need? Try “staging”, “database”, “login”…" @keydown="onJumpKey">
      <ul>
        <li v-for="(r, i) in results" :key="r.url">
          <button :class="{ on: i === picked }" @mouseenter="picked = i" @click="go(r.url)">
            <span class="ic">{{ r.icon }}</span>
            <span class="t">{{ r.label }}<small>{{ r.where }}</small></span>
          </button>
        </li>
        <li v-if="!results.length" class="none">Nothing matches. Try a shorter word.</li>
      </ul>
      <p class="note"><kbd>↑</kbd><kbd>↓</kbd> to pick, <kbd>Enter</kbd> to go, <kbd>Esc</kbd> to close</p>
    </div>
  </div>

  <!-- Your setup -->
  <div v-if="setupOpen" class="modal-wrap" @click.self="setupOpen = false">
    <div class="modal" role="dialog" aria-label="Your setup">
      <h3>Your setup</h3>
      <p class="note">Every “Say this to Claude” box fills itself in from here. It stays in this browser. (No app ID needed: your agent looks the app up by name.)</p>
      <div class="setup-grid">
        <label class="field">Server address<input v-model="store.setup.server" spellcheck="false"><small>Where your Fresh Breath runs</small></label>
        <label class="field">App name<input v-model="store.setup.app"><small>What you call it</small></label>
        <label class="field">Web path<input v-model="store.setup.slug" spellcheck="false" :aria-invalid="!!slugIssue"><small :class="{ bad: slugIssue }">{{ slugIssue || 'The end of the app’s address, like tix' }}</small></label>
      </div>
      <p style="margin-top:16px"><button class="btn" @click="setupOpen = false">Done</button></p>
    </div>
  </div>

  <div class="toast" :class="{ show: toast.shown }" role="status">{{ toast.text }}</div>
</template>
