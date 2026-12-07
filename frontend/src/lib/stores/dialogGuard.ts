// Tracks open dialogs that should prevent background reloads from destroying
// the component tree (e.g., folder picker dialog dismissed by sync reload).
let count = 0
const emptyListeners = new Set<() => void>()

export function dialogGuardOpen() {
  count++
}

export function dialogGuardClose() {
  count = Math.max(0, count - 1)
  if (count === 0) {
    for (const cb of [...emptyListeners]) {
      cb()
    }
  }
}

export function isDialogGuardActive(): boolean {
  return count > 0
}

export function onDialogGuardEmpty(cb: () => void): () => void {
  emptyListeners.add(cb)
  return () => {
    emptyListeners.delete(cb)
  }
}
