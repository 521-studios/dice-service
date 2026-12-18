// @521studios/dice-pixels: pair Pixels dice, keep them connected, emit faces.
// The host app decides where a face goes (the dice service's /roll with
// `physical`, or a game). Pairing UI stays in the host.
//
// pixels-web-connect's source repo is gone (2026-12); it's pinned to 1.3.1
// and imported only here (521-architect #50).
import { requestPixel, repeatConnect } from '@systemic-games/pixels-web-connect'

// sidesOf maps a Pixels dieType to the dice service's sides, or null for a
// die it can't take as a plain dN (d00 reads 00-90, fudge dice).
export function sidesOf (dieType) {
  if (dieType === 'd6pipped') return 6
  const m = /^d(\d+)$/.exec(dieType)
  return m && dieType !== 'd00' ? Number(m[1]) : null
}

// createPixels({onRoll, onStatus}) -> {pair, forget, list}.
// onRoll({pixel_id, sides, face, battery, die_type}): battery is 0..1.
// onStatus({pixel_id, status}): Pixels' status (connecting, ready,
// disconnected ...). A die that drops is reconnected until forgotten.
export function createPixels ({ onRoll = () => {}, onStatus = () => {}, lib = { requestPixel, repeatConnect } } = {}) {
  const dice = new Map() // pixel_id -> {pixel, off}

  function attach (pixel) {
    const id = String(pixel.pixelId)
    const roll = face => onRoll({
      pixel_id: id,
      sides: sidesOf(pixel.dieType),
      face,
      battery: typeof pixel.batteryLevel === 'number' ? pixel.batteryLevel / 100 : null,
      die_type: pixel.dieType
    })
    const status = ({ status }) => {
      onStatus({ pixel_id: id, status })
      if (status === 'disconnected') {
        lib.repeatConnect(pixel).catch(() => onStatus({ pixel_id: id, status: 'lost' }))
      }
    }
    pixel.addEventListener('roll', roll)
    pixel.addEventListener('statusChanged', status)
    dice.set(id, {
      pixel,
      off: () => {
        pixel.removeEventListener('roll', roll)
        pixel.removeEventListener('statusChanged', status)
      }
    })
    return id
  }

  return {
    // pair opens the browser's Bluetooth chooser (needs a user gesture).
    async pair () {
      const pixel = await lib.requestPixel()
      const id = String(pixel.pixelId)
      dice.get(id)?.off() // re-pairing the same die replaces its listeners
      dice.delete(id)
      await lib.repeatConnect(pixel)
      attach(pixel)
      return { pixel_id: id, sides: sidesOf(pixel.dieType), die_type: pixel.dieType, name: pixel.name }
    },
    async forget (id) {
      const d = dice.get(String(id))
      if (!d) return
      dice.delete(String(id))
      d.off()
      await d.pixel.disconnect?.()
    },
    list: () => [...dice.keys()]
  }
}
