// Adapted from lm-detector at 6060f691bd8190b71dbf5300bb80d6233fa82fca.
// Copyright (c) 2026 xqy2006. MIT license in licenses/lm-detector.txt.
const VALUE_MIN = 1;
const VALUE_MAX = 355;
const DIMENSION = VALUE_MAX - VALUE_MIN + 1;
const ALPHA = 0.5;

function parseNumbers(text) {
  const runs = [];
  let current = [];
  let previousEnd = 0;
  for (const match of String(text).matchAll(/\d+/g)) {
    const separator = String(text).slice(previousEnd, match.index);
    const value = Number(match[0]);
    if (current.length && /\p{L}/u.test(separator)) {
      runs.push(current);
      current = [];
    }
    if (value >= VALUE_MIN && value <= VALUE_MAX) current.push(value);
    previousEnd = match.index + match[0].length;
  }
  if (current.length) runs.push(current);
  return runs.reduce((best, run) => run.length > best.length ? run : best, []);
}

/**
 * The part of an answer that enters the fingerprint: its first `expectedCount` valid numbers.
 * Some models keep writing past the requested count. Enrollment and scoring both cut there, so a reference
 * answer and a detected answer of the same model cover the same stretch of the sequence.
 */
function requestedNumbers(numbers, expectedCount) {
  return expectedCount > 0 ? numbers.slice(0, expectedCount) : numbers;
}

function countNumbers(numbers) {
  const counts = Array(DIMENSION).fill(0);
  numbers.forEach((number) => { counts[number - VALUE_MIN] += 1; });
  return counts;
}

function hellingerFeature(counts) {
  const total = counts.reduce((sum, value) => sum + value, 0) + ALPHA * DIMENSION;
  return counts.map((value) => Math.sqrt((value + ALPHA) / total));
}

function splitIntoFour(values) {
  const base = Math.floor(values.length / 4);
  const remainder = values.length % 4;
  const chunks = [];
  let start = 0;
  for (let index = 0; index < 4; index += 1) {
    const size = base + (index < remainder ? 1 : 0);
    chunks.push(values.slice(start, start + size));
    start += size;
  }
  return chunks;
}

function orderedBlockFeature(numbers) {
  const pieces = [];
  for (const chunk of splitIntoFour(numbers)) {
    const bins = Array(16).fill(0.5);
    for (const value of chunk) {
      const index = Math.min(15, Math.floor(((value - 1) / 355) * 16));
      bins[index] += 1;
    }
    const total = bins.reduce((sum, value) => sum + value, 0);
    pieces.push(...bins.map((value) => Math.sqrt(value / total)));
  }
  const lastDigits = Array(10).fill(0.5);
  numbers.forEach((value) => { lastDigits[value % 10] += 1; });
  const lastTotal = lastDigits.reduce((sum, value) => sum + value, 0);
  pieces.push(...lastDigits.map((value) => Math.sqrt(value / lastTotal)));
  return pieces;
}

const CENTRES = Array.from({length: 24}, (_, i) => 1 + i * 354 / 23)
const LAGS = [1, 2, 3, 5, 8, 13, 21, 34]


const mean = (values) => values.reduce((sum, x) => sum + x, 0) / values.length
const fraction = (length, test) => {
  let hits = 0
  for (let i = 0; i < length; i++) if (test(i)) hits++
  return hits / length
}

function positionKernel(x) {
  const n = x.length, out = Array(34 * 3).fill(0)
  x.forEach((value, position) => {
    const t = (position + .5) * 2 / n - 1, basis = [t, .5 * (3 * t * t - 1), .5 * (5 * t ** 3 - 3 * t)]
    const features = [...CENTRES.map(centre => Math.exp(-.5 * ((value - centre) / 20) ** 2)),
      ...Array.from({length: 10}, (_, digit) => digit === value % 10 ? 1 : 0)]
    features.forEach((weight, k) => basis.forEach((b, j) => { out[k * 3 + j] += weight * b / n }))
  })
  return out
}

function centredTransitions(symbols, bins) {
  const joint = Array(bins * bins).fill(.5), total = symbols.length - 1 + .5 * bins * bins
  for (let i = 1; i < symbols.length; i++) joint[symbols[i - 1] * bins + symbols[i]] += 1
  for (let i = 0; i < joint.length; i++) joint[i] /= total
  const rows = Array.from({length: bins}, (_, a) => joint.slice(a * bins, a * bins + bins).reduce((s, v) => s + v, 0))
  const columns = Array.from({length: bins}, (_, b) => rows.reduce((s, _, a) => s + joint[a * bins + b], 0))
  return joint.map((value, i) => value - rows[Math.floor(i / bins)] * columns[i % bins])
}

function sequenceFeatures(x) {
  const n = x.length, m = mean(x), sd = Math.max(Math.sqrt(mean(x.map(v => (v - m) ** 2))), 1)
  const s = x.map(v => (v - m) / sd), out = []
  for (const lag of LAGS) {
    const count = n - lag, d = Array.from({length: count}, (_, i) => x[i + lag] - x[i])
    out.push(mean(d.map((_, i) => s[i + lag] * s[i])), mean(d.map(Math.abs)) / 355, fraction(count, i => d[i] > 0),
      fraction(count, i => d[i] === 0), fraction(count, i => Math.abs(d[i]) <= 5), fraction(count, i => Math.abs(d[i]) <= 20))
  }
  out.push(...centredTransitions(x.map(v => Math.min(7, Math.floor((v - 1) * 8 / 355))), 8))
  out.push(...centredTransitions(x.map(v => v % 10), 10))
  const difference = Array.from({length: n - 1}, (_, i) => x[i + 1] - x[i])
  const zStep = Array.from({length: n - 1}, (_, i) => Math.abs(s[i + 1] - s[i]))
  out.push(fraction(n - 2, i => Math.sign(difference[i + 1]) === Math.sign(difference[i])),
    fraction(n - 2, i => difference[i + 1] === difference[i]),
    fraction(n - 1, i => x[i] % 10 === x[i + 1] % 10),
    fraction(n - 1, i => zStep[i] > 1), fraction(n - 1, i => zStep[i] > 2))
  const buckets = x.map(v => Math.min(15, Math.floor((v - 1) * 16 / 355)))
  for (const width of [4, 8, 16]) {
    let sum = 0
    for (let i = 0; i + width <= n; i++) sum += new Set(buckets.slice(i, i + width)).size / width
    out.push(sum / (n - width + 1))
  }
  return out
}

function positionalFeatures(numbers) {
  return [hellingerFeature(countNumbers(numbers)), orderedBlockFeature(numbers), positionKernel(numbers), sequenceFeatures(numbers)]
}

/** Cells per side of the square palette. */
export const PALETTE_SIZE = 12
const PALETTE_INKS = 6
const CELLS = PALETTE_SIZE ** 2
const DEEP_CELLS = 23
const LIGHT_CELLS = 21

const dot = (a, b) => a.reduce((sum, value, i) => sum + value * b[i], 0)

/** Each block is centred, scaled, set to unit length and weighted, as `fitTransform` does during fitting. */
function paletteFeatures(numbers, blocks) {
  return positionalFeatures(numbers).flatMap((block, j) => {
    const { mean, scale, weight } = blocks[j]
    const scaled = block.map((value, i) => (value - mean[i]) / scale[i])
    const length = Math.max(Math.sqrt(dot(scaled, scaled)), 1e-12)
    return scaled.map(value => value / length * Math.sqrt(weight))
  })
}

/** Coordinates of a group of answers; the features are averaged first, so one group gives one palette. */
function paletteCoordinates(answers, palette) {
  const rows = answers.map(numbers => paletteFeatures(numbers, palette.blocks))
  const centred = palette.center.map((value, i) => rows.reduce((sum, row) => sum + row[i], 0) / rows.length - value)
  return palette.projection.map((row, k) => (dot(row, centred) - palette.offset[k]) * palette.gain[k])
}

function oklchToLinearRgb(l, c, h) {
  const a = c * Math.cos(h * Math.PI / 180), b = c * Math.sin(h * Math.PI / 180)
  const long = (l + .3963377774 * a + .2158037573 * b) ** 3
  const medium = (l - .1055613458 * a - .0638541728 * b) ** 3
  const short = (l - .0894841775 * a - 1.2914855480 * b) ** 3
  return [
    4.0767416621 * long - 3.3077115913 * medium + .2309699292 * short,
    -1.2684380046 * long + 2.6097574011 * medium - .3413193965 * short,
    -.0041960863 * long - .7034186147 * medium + 1.7076147010 * short,
  ]
}

const inGamut = (rgb) => rgb.every(value => value >= -1e-4 && value <= 1 + 1e-4)

/** sRGB hex for an OKLCH colour; chroma is lowered until the colour fits, so lightness and hue stay put. */
function hex(l, c, h) {
  if (!inGamut(oklchToLinearRgb(l, c, h))) {
    let low = 0, high = c
    for (let step = 0; step < 16; step++) {
      const middle = (low + high) / 2
      if (inGamut(oklchToLinearRgb(l, middle, h))) low = middle
      else high = middle
    }
    c = low
  }
  return '#' + oklchToLinearRgb(l, c, h).map(value => {
    const linear = Math.min(1, Math.max(0, value))
    const encoded = linear <= .0031308 ? 12.92 * linear : 1.055 * linear ** (1 / 2.4) - .055
    return Math.round(encoded * 255).toString(16).padStart(2, '0')
  }).join('')
}

const wrap = (h) => (h % 360 + 360) % 360
/** Moves hue `h` toward `target` by at most `amount` degrees. */
function towards(h, target, amount) {
  const difference = wrap(target - h + 180) - 180
  return h + Math.sign(difference) * Math.min(Math.abs(difference), amount)
}
/** 1 at orange-yellow, falling to 0 for blues and purples. */
const warmth = (h) => Math.exp(-(((wrap(h - 75 + 180) - 180) / 50) ** 2))

/** The angle of a coordinate pair as a hue. Hues 100–140 (olive and khaki) are skipped so that no ink looks muddy. */
function inkHue(x, y) {
  const t = wrap(Math.atan2(y, x) * 180 / Math.PI) / 360 * 320
  return t < 100 ? t : t + 40
}

/** Shadows of warm inks turn toward red and the others toward blue, never toward brown; lights turn toward yellow. */
function tone(h, c, level) {
  if (level === 0) return hex(.40, Math.min(c, .13), h > 15 && h < 100 ? wrap(h - 35) : towards(h, 265, 15))
  if (level === 1) return hex(.68 + .1 * warmth(h), c, h)
  return hex(.89, c * .45, towards(h, 90, 10))
}

/**
 * Hex colours of the palette, row by row. Inks claim cells through fixed fields, so fingerprints with the
 * same inks in similar amounts look alike; tone coordinates move the dark and light cells.
 */
function paletteCells(coordinates, palette) {
  const inks = Array.from({ length: PALETTE_INKS }, (_, k) => {
    const [x, y, w] = coordinates.slice(3 * k, 3 * k + 3)
    return {
      hue: inkHue(x, y), chroma: .05 + .17 * Math.tanh(Math.hypot(x, y)),
      // Earlier coordinates separate models better, so their inks cover a little more.
      weight: 1.4 * (.9 * Math.tanh(w / 1.2) + .6 - 1.2 * k / (PALETTE_INKS - 1)),
    }
  })
  const pattern = Array.from({ length: CELLS }, (_, cell) =>
    palette.tone_basis.reduce((sum, field, j) => sum + coordinates[3 * PALETTE_INKS + j] * field[cell], 0))
  const spread = Math.max(Math.sqrt(pattern.reduce((sum, value) => sum + value * value, 0) / CELLS), 1e-9)
  const levels = new Array(CELLS)
  Array.from({ length: CELLS }, (_, cell) => cell)
    .sort((a, b) => (.6 * pattern[a] / spread + .8 * palette.tone_field[a]) - (.6 * pattern[b] / spread + .8 * palette.tone_field[b]))
    .forEach((cell, rank) => { levels[cell] = rank < DEEP_CELLS ? 0 : rank < CELLS - LIGHT_CELLS ? 1 : 2 })
  return levels.map((level, cell) => {
    let best = 0
    for (let k = 1; k < PALETTE_INKS; k++) {
      if (inks[k].weight + palette.ink_fields[k][cell] > inks[best].weight + palette.ink_fields[best][cell]) best = k
    }
    return tone(inks[best].hue, inks[best].chroma, level)
  })
}

export function samplePalette(samples, palette) {
  const answers = samples.filter(sample => sample.accepted)
    .map(sample => requestedNumbers(parseNumbers(sample.reply || ''), sample.expected_count))
    .filter(numbers => numbers.length >= 80);
  return answers.length ? paletteCells(paletteCoordinates(answers, palette), palette) : [];
}
