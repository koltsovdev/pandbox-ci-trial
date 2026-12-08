import { MAX_UPLOAD_BYTES } from './attachmentFiles'
import { binarySize } from './ui/formatNumber'

export const MAX_BATCH_FILES = 10
export const MAX_PENDING_BYTES = 50 * 1024 * 1024
export const MAX_IMAGE_DIMENSION = 16_384
export const MAX_IMAGE_PIXELS = 40_000_000

export type TerminalImage = { file: File; format: 'png' | 'jpeg'; storageName: string; width: number; height: number }

export async function inspectImage(file: File): Promise<TerminalImage> {
  if (file.size === 0) throw new Error('The image is empty.')
  if (file.size > MAX_UPLOAD_BYTES) throw new Error(`Images must be ${binarySize(MAX_UPLOAD_BYTES)} or smaller.`)
  const bytes = new Uint8Array(await file.arrayBuffer())
  let format: TerminalImage['format']
  let dimensions: { width: number; height: number }
  if (isPNG(bytes)) {
    format = 'png'
    dimensions = { width: readU32(bytes, 16), height: readU32(bytes, 20) }
    if (hasPNGChunk(bytes, 'acTL')) throw new Error('Animated PNG images are not supported.')
  } else if (isJPEG(bytes)) {
    format = 'jpeg'
    dimensions = jpegDimensions(bytes)
  } else {
    throw new Error('Only valid PNG and JPEG images are supported.')
  }
  if (!dimensions.width || !dimensions.height || dimensions.width > MAX_IMAGE_DIMENSION || dimensions.height > MAX_IMAGE_DIMENSION || dimensions.width * dimensions.height > MAX_IMAGE_PIXELS) {
    throw new Error('The image dimensions are too large (maximum 40 megapixels and 16384 px per side).')
  }
  if (typeof createImageBitmap === 'function') {
    let bitmap: ImageBitmap
    try { bitmap = await createImageBitmap(file) } catch { throw new Error('The image is damaged or cannot be decoded.') }
    try {
      const orientation = format === 'jpeg' ? jpegOrientation(bytes) : 1
      const decoded = orientation >= 5 && orientation <= 8 ? { width: dimensions.height, height: dimensions.width } : dimensions
      if (bitmap.width !== decoded.width || bitmap.height !== decoded.height) throw new Error('The image dimensions are inconsistent.')
    } finally { bitmap.close() }
  }
  const id = globalThis.crypto?.randomUUID?.().replaceAll('-', '') ?? `${Date.now().toString(36)}${Math.random().toString(36).slice(2)}`
  return { file, format, storageName: `image-${id}.${format === 'jpeg' ? 'jpg' : 'png'}`, ...dimensions }
}

// createImageBitmap applies EXIF orientation by default. Keep the dimensions
// read from the JPEG frame for resource limits, then compare the decoder with
// the display dimensions described by the TIFF orientation tag.
function jpegOrientation(bytes: Uint8Array) {
  let offset = 2
  while (offset + 4 <= bytes.length) {
    if (bytes[offset] !== 0xff) return 1
    while (offset < bytes.length && bytes[offset] === 0xff) offset++
    const marker = bytes[offset++]
    if (marker === 0xd9 || marker === 0xda) return 1
    if (marker >= 0xd0 && marker <= 0xd7) continue
    if (offset + 2 > bytes.length) return 1
    const length = readU16(bytes, offset)
    if (length < 2 || offset + length > bytes.length) return 1
    if (marker === 0xe1 && length >= 16 && String.fromCharCode(...bytes.slice(offset + 2, offset + 8)) === 'Exif\0\0') {
      const tiff = offset + 8
      const little = bytes[tiff] === 0x49 && bytes[tiff + 1] === 0x49
      const big = bytes[tiff] === 0x4d && bytes[tiff + 1] === 0x4d
      if (!little && !big) return 1
      const u16 = (at: number) => at + 2 <= bytes.length ? (little ? bytes[at] | (bytes[at + 1] << 8) : readU16(bytes, at)) : -1
      const u32 = (at: number) => {
        if (at + 4 > bytes.length) return -1
        return little
          ? (bytes[at] + bytes[at + 1] * 0x100 + bytes[at + 2] * 0x10000 + bytes[at + 3] * 0x1000000) >>> 0
          : readU32(bytes, at)
      }
      if (u16(tiff + 2) !== 42) return 1
      const ifd = tiff + u32(tiff + 4)
      if (ifd < tiff || ifd + 2 > offset + length) return 1
      const entries = u16(ifd)
      if (entries < 0 || ifd + 2 + entries * 12 > offset + length) return 1
      for (let index = 0; index < entries; index++) {
        const entry = ifd + 2 + index * 12
        if (u16(entry) !== 0x0112) continue
        if (u16(entry + 2) !== 3 || u32(entry + 4) !== 1) return 1
        const value = u16(entry + 8)
        return value >= 1 && value <= 8 ? value : 1
      }
    }
    offset += length
  }
  return 1
}

function isPNG(bytes: Uint8Array) {
  return bytes.length >= 24 && [137, 80, 78, 71, 13, 10, 26, 10].every((value, index) => bytes[index] === value) &&
    String.fromCharCode(...bytes.slice(12, 16)) === 'IHDR'
}

function isJPEG(bytes: Uint8Array) { return bytes.length >= 4 && bytes[0] === 0xff && bytes[1] === 0xd8 && bytes.at(-2) === 0xff && bytes.at(-1) === 0xd9 }
function readU16(bytes: Uint8Array, offset: number) { return (bytes[offset] << 8) | bytes[offset + 1] }
function readU32(bytes: Uint8Array, offset: number) { return ((bytes[offset] * 0x1000000) + (bytes[offset + 1] << 16) + (bytes[offset + 2] << 8) + bytes[offset + 3]) >>> 0 }

function hasPNGChunk(bytes: Uint8Array, expected: string) {
  let offset = 8
  while (offset + 12 <= bytes.length) {
    const length = readU32(bytes, offset)
    if (length > bytes.length - offset - 12) return false
    if (String.fromCharCode(...bytes.slice(offset + 4, offset + 8)) === expected) return true
    offset += 12 + length
  }
  return false
}

function jpegDimensions(bytes: Uint8Array) {
  let offset = 2
  while (offset + 8 < bytes.length) {
    if (bytes[offset] !== 0xff) throw new Error('The JPEG image is damaged.')
    while (bytes[offset] === 0xff) offset++
    const marker = bytes[offset++]
    if (marker === 0xd9 || marker === 0xda) break
    if (marker >= 0xd0 && marker <= 0xd7) continue
    if (offset + 2 > bytes.length) break
    const length = readU16(bytes, offset)
    if (length < 2 || offset + length > bytes.length) break
    if ([0xc0, 0xc1, 0xc2, 0xc3, 0xc5, 0xc6, 0xc7, 0xc9, 0xca, 0xcb, 0xcd, 0xce, 0xcf].includes(marker)) {
      if (length < 7) break
      return { height: readU16(bytes, offset + 3), width: readU16(bytes, offset + 5) }
    }
    offset += length
  }
  throw new Error('The JPEG image is damaged or unsupported.')
}
