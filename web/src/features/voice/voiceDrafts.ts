export type VoiceDraft = { id: string; audio: Blob; conversation?: boolean };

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

export const voiceDrafts = {
  first: async () => (await recordingRequest<VoiceDraft[]>("readonly", store => store.getAll(undefined, 1)))[0],
  save: (draft: VoiceDraft) => recordingRequest("readwrite", store => store.put(draft)),
  remove: (id: string) => recordingRequest("readwrite", store => store.delete(id)),
  clear: () => typeof indexedDB !== "undefined" ? recordingRequest("readwrite", store => store.clear()) : Promise.resolve(),
};
