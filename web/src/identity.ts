// randomUUID() is restricted to secure browser contexts. Pandbox deliberately
// supports localhost/plain-HTTP deployments, while getRandomValues() remains
// available there. Generate RFC 4122 version 4 identifiers from that primitive
// so client and idempotency identities do not depend on the transport scheme.
export function newIdentity(): string {
  const bytes = new Uint8Array(16)
  globalThis.crypto.getRandomValues(bytes)
  bytes[6] = (bytes[6] & 0x0f) | 0x40
  bytes[8] = (bytes[8] & 0x3f) | 0x80
  const hex = Array.from(bytes, value => value.toString(16).padStart(2, '0'))
  return `${hex.slice(0, 4).join('')}-${hex.slice(4, 6).join('')}-${hex.slice(6, 8).join('')}-${hex.slice(8, 10).join('')}-${hex.slice(10).join('')}`
}
