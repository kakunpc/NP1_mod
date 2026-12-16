export type UpdateMode = 'immediate' | 'next-boot' | 'check' | 'off'
export type UpdateSettings = { mode: UpdateMode; allow4G: boolean }
export type UpdateCandidate = { version: string; notes?: string; size?: number; reason?: string }
export type UpdateProgress = {
  stage: string
  version?: string
  storage?: 'sd' | 'internal'
  unit?: 'bytes' | 'files'
  done: number
  total: number
  bytesPerSecond?: number
  remainingSeconds?: number
  estimatedRemainingSeconds?: number
  elapsedSeconds: number
  sampledAt: string
}
export type UpdateStatus = {
  progress?: UpdateProgress
  durationSeconds?: number
  settings: UpdateSettings
  current: string
  latest?: UpdateCandidate
  candidates?: UpdateCandidate[]
  pendingVersion?: string
  lastChecked?: string
  phase?: 'checking' | 'downloading' | 'applying'
  result?: string
  message?: string
}

export const updateEndpoint = '/system/np1cc-update'

export function updateDuration(seconds: number) {
  const s = Math.max(0, Math.round(seconds))
  return s < 60 ? `${s}秒` : `${Math.floor(s / 60)}分${String(s % 60).padStart(2, '0')}秒`
}
