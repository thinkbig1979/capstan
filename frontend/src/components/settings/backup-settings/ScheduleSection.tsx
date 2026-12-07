import { Label } from '@/components/ui/label'
import { Switch } from '@/components/ui/switch'
import { HelpHint } from '@/components/ui/help-hint'
import { ScheduleTimeDaysFields } from '../ScheduleModeFields'
import type { Draft } from './types'

interface ScheduleSectionProps {
  draft: Draft
  onChange: <K extends keyof Draft>(key: K, value: Draft[K]) => void
}

export function ScheduleSection({ draft, onChange }: ScheduleSectionProps) {
  return (
    <div className="space-y-4 pt-4 border-t">
      <h3 className="text-lg font-medium">Backup schedule</h3>

      <div className="flex items-center gap-3">
        <Switch
          id="backup-schedule-enabled"
          checked={draft.scheduleEnabled}
          onCheckedChange={(v) => onChange('scheduleEnabled', v)}
        />
        <div>
          <Label htmlFor="backup-schedule-enabled">Run scheduled backups</Label>
          <p className="text-xs text-muted-foreground">
            Back up every stack that has backups turned on, at a set time on the days you choose.
          </p>
        </div>
      </div>

      {draft.scheduleEnabled && (
        <ScheduleTimeDaysFields
          idPrefix="backup-schedule"
          time={draft.scheduleTime}
          onTimeChange={(time) => onChange('scheduleTime', time)}
          days={draft.scheduleDays}
          onDaysChange={(days) => onChange('scheduleDays', days)}
          serverTimezone={draft.serverTimezone}
          serverTimeOffset={draft.serverTimeOffset}
        />
      )}

      <div className="flex items-center gap-3">
        <Switch
          id="backup-sync-after"
          checked={draft.syncAfterBackup}
          onCheckedChange={(v) => onChange('syncAfterBackup', v)}
        />
        <div>
          <Label htmlFor="backup-sync-after">Sync to cloud after each backup</Label>
          <p className="text-xs text-muted-foreground">
            Run rclone sync automatically after every successful backup.
          </p>
        </div>
      </div>

      <div className="flex items-center gap-3">
        <Switch
          id="backup-verify-weekly"
          checked={draft.verifyWeekly}
          onCheckedChange={(v) => onChange('verifyWeekly', v)}
        />
        <div>
          <div className="flex items-center gap-1.5">
            <Label htmlFor="backup-verify-weekly">Check the repository weekly</Label>
            <HelpHint label="Weekly repository check" topic="backup.verify">
              <p>
                Reads a 5% sample of the stored data after a scheduled backup, at most once a
                week.
              </p>
              <p>It only runs while scheduled backups are on.</p>
            </HelpHint>
          </div>
          <p className="text-xs text-muted-foreground">
            After a scheduled backup, once a week, read 5% of the backup data to confirm it can
            be restored. A failed check shows a warning; backups keep running.
          </p>
        </div>
      </div>
    </div>
  )
}
