import { afterEach, describe, expect, it, vi } from 'vitest'
import { filesFromTransfer, MAX_UPLOAD_BYTES } from './attachmentFiles'
import { inspectImage } from './terminalImages'

function png(width = 2, height = 3) {
  const bytes = new Uint8Array(24); bytes.set([137, 80, 78, 71, 13, 10, 26, 10], 0); bytes.set([73, 72, 68, 82], 12)
  new DataView(bytes.buffer).setUint32(16, width); new DataView(bytes.buffer).setUint32(20, height)
  return new File([bytes], 'unsafe $ name.png', { type: '' })
}

function orientedJPEG(orientation: number) {
  return new File([new Uint8Array([
    0xff, 0xd8,
    0xff, 0xe1, 0, 34,
    0x45, 0x78, 0x69, 0x66, 0, 0,
    0x49, 0x49, 0x2a, 0, 8, 0, 0, 0,
    1, 0,
    0x12, 0x01, 3, 0, 1, 0, 0, 0, orientation, 0, 0, 0,
    0, 0, 0, 0,
    0xff, 0xc0, 0, 11, 8, 0, 3, 0, 2, 1, 1, 0, 0, 0xff, 0xd9,
  ])], 'rotated.jpg', { type: 'image/jpeg' })
}

describe('terminal images', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('recognizes bytes without trusting MIME or the original name', async () => {
    vi.stubGlobal('crypto', { randomUUID: () => '12345678-1234-1234-1234-123456789abc' })
    await expect(inspectImage(png())).resolves.toMatchObject({ format: 'png', width: 2, height: 3, storageName: 'image-12345678123412341234123456789abc.png' })
  })

  it('accepts JPEGs whose EXIF orientation swaps decoded dimensions', async () => {
    const close = vi.fn()
    vi.stubGlobal('createImageBitmap', vi.fn(async () => ({ width: 3, height: 2, close })))
    await expect(inspectImage(orientedJPEG(6))).resolves.toMatchObject({ format: 'jpeg', width: 2, height: 3 })
    expect(close).toHaveBeenCalledOnce()
  })

  it('accepts JPEG signatures and the exact 10 MiB boundary', async () => {
    const jpeg = new Uint8Array([0xff, 0xd8, 0xff, 0xc0, 0, 11, 8, 0, 3, 0, 2, 1, 1, 0, 0, 0xff, 0xd9])
    await expect(inspectImage(new File([jpeg], 'wrong.png', { type: 'image/png' }))).resolves.toMatchObject({ format: 'jpeg', width: 2, height: 3 })
    const exact = new Uint8Array(MAX_UPLOAD_BYTES); exact.set(await png().arrayBuffer().then(buffer => new Uint8Array(buffer)))
    await expect(inspectImage(new File([exact], 'exact.png'))).resolves.toMatchObject({ format: 'png', width: 2, height: 3 })
  })

  it('rejects empty, malformed, oversized-dimension, and oversized images', async () => {
    await expect(inspectImage(new File([], 'empty.png'))).rejects.toThrow('empty')
    await expect(inspectImage(new File([new Uint8Array([1, 2, 3])], 'fake.png', { type: 'image/png' }))).rejects.toThrow('Only valid')
    await expect(inspectImage(png(16_384, 16_384))).rejects.toThrow('dimensions')
    const large = new File([new Uint8Array(MAX_UPLOAD_BYTES), new Uint8Array([0])], 'large.png')
    await expect(inspectImage(large)).rejects.toThrow('10 MiB')
  })

  it('prefers item files and does not duplicate the files fallback', () => {
    const file = png()
    const transfer = { items: [{ kind: 'file', getAsFile: () => file }], files: [file], types: ['Files'] } as unknown as DataTransfer
    expect(filesFromTransfer(transfer).files).toEqual([file])
  })

  it('reports URL-only image drags without fetching them', () => {
    const transfer = { items: [], files: [], types: ['text/html', 'text/uri-list'] } as unknown as DataTransfer
    expect(filesFromTransfer(transfer)).toEqual({ files: [], urlOnly: true })
  })
})
