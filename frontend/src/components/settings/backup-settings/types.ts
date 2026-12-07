export type Source = 'env' | 'db' | 'default'

/**
 * The numeric fields below are null while their input is empty. Empty is not
 * 0 (0 keeps no snapshots): useBackupForm blocks Save until they are filled
 * (agent-os-z91e.15).
 */
export interface Draft {
  repository: string
  keepDaily: number | null
  keepWeekly: number | null
  keepMonthly: number | null
  keepYearly: number | null
  autoPrune: boolean
  /** Whether scheduled backups run, at scheduleTime on scheduleDays. */
  scheduleEnabled: boolean
  /** "HH:MM" in server local time. */
  scheduleTime: string
  /** Go weekday ints, 0 = Sunday, ascending. */
  scheduleDays: number[]
  /**
   * Display-only, carried on the draft so ScheduleSection stays presentational
   * like its sibling sections. Never edited, and buildPayload never emits them.
   */
  serverTimezone: string
  serverTimeOffset: string
  syncAfterBackup: boolean
  verifyWeekly: boolean
  rcloneRemote: string
  /**
   * Display-only, like serverTimezone: the remote as the server sent it and
   * whether its keys were masked (agent-os-qnso). CloudSection shows the
   * "stored, hidden" hint while the field still holds that value. Never edited,
   * and buildPayload never emits them.
   */
  savedRcloneRemote: string
  rcloneRemoteHasCredential: boolean
  rclonePath: string
  rcloneTransfers: number | null
}
