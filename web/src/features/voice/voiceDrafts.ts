export type VoiceDraft = { id: string; owner?: string; audio: Blob; conversation?: boolean; recordingMs?: number };

async function recordingRequest<T>(mode: IDBTransactionMode, action: (store: IDBObjectStore) => IDBRequest<T>) {
  const database = await new Promise<IDBDatabase>((resolve, reject) => {
    const opening = indexedDB.open("pandbox-voice-drafts", 1);
    opening.onupgradeneeded = () => opening.result.createObjectStore("recordings", { keyPath: "id" });
    opening.onsuccess = () => resolve(opening.result);
    opening.onerror = () => reject(opening.error);
  });
  try {
    return await new Promise<T>((resolve, reject) => {
      const transaction = database.transaction("recordings", mode);
      const request = action(transaction.objectStore("recordings"));
      transaction.oncomplete = () => resolve(request.result);
      transaction.onabort = () => reject(transaction.error);
    });
  } finally {
    database.close();
  }
}

// A newly recorded draft has a unique ID. Restoring tabs must first win the lock.
export function holdRecording(id: string) {
  let unlock!: () => void;
  const held = new Promise<void>(resolve => { unlock = resolve; });
  const acquired = new Promise<boolean>(resolve => {
    if (!navigator.locks) return resolve(true);
    void navigator.locks.request(`pandbox-voice:${id}`, { ifAvailable: true }, lock => {
      resolve(!!lock);
      if (lock) return held;
    }).catch(() => resolve(false));
  });
  return { acquired, unlock };
}

async function first(owner: string): Promise<(VoiceDraft & { unlock?: () => void }) | undefined> {
  const keys = await recordingRequest("readonly", store => store.getAllKeys());
  for (const key of keys) {
    const { acquired, unlock } = holdRecording(String(key));
    if (!await acquired) continue;
    let claimed = false;
    try {
      const draft = await recordingRequest<VoiceDraft | undefined>("readonly", store => store.get(key));
      // Older recordings have no owner and must remain recoverable.
      if (!draft || (draft.owner !== undefined && draft.owner !== owner)) continue;
      claimed = true;
      return { ...draft, unlock };
    } finally {
      if (!claimed) unlock();
    }
  }
}

// IndexedDB is opened per operation. Keep writes in order even across logout.
let writes = Promise.resolve();
function write<T>(action: (store: IDBObjectStore) => IDBRequest<T>) {
  const result = writes.then(() => recordingRequest("readwrite", action));
  writes = result.then(() => {}, () => {});
  return result;
}

const generationKey = "pandbox.voice.generation";
let localGeneration = 0;

function generation() {
  try {
    const shared = Number(localStorage.getItem(generationKey));
    if (Number.isSafeInteger(shared)) localGeneration = Math.max(shared, localGeneration);
  } catch { /* Storage is restricted. Keep tracking logout in this tab. */ }
  return localGeneration;
}

export const voiceDrafts = {
  first,
  generation,
  save: (draft: VoiceDraft, started = generation()) => write(store => {
    // A different tab may have signed out while this write was queued.
    if (started !== generation()) throw new Error("The recording belongs to an earlier session.");
    return store.put(draft);
  }),
  remove: (id: string) => write(store => store.delete(id)),
  clear: () => {
    localGeneration = generation() + 1;
    try { localStorage.setItem(generationKey, String(localGeneration)); }
    catch { /* The local generation still invalidates pending saves. */ }
    return typeof indexedDB !== "undefined" ? write(store => store.clear()) : Promise.resolve();
  },
};
