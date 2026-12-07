import type { ReactNode } from 'react'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { WEEKDAYS } from '@/lib/format'

export interface ScheduleTimeDaysFieldsProps {
  /** "HH:MM" */
  time: string
  onTimeChange: (time: string) => void
  /** Go weekday ints, 0 = Sunday. */
  days: number[]
  onDaysChange: (days: number[]) => void
  serverTimezone: string
  serverTimeOffset: string
  /** Namespaces every id, so two instances can sit on one page. */
  idPrefix: string
}

/**
 * Says which clock the times are read on. Shown under every schedule, so the
 * time field never reads as the browser's own zone.
 */
function ServerTimezoneNote({
  serverTimezone,
  serverTimeOffset,
}: Pick<ScheduleTimeDaysFieldsProps, 'serverTimezone' | 'serverTimeOffset'>) {
  return (
    <p className="text-xs text-muted-foreground">
      Times are in {serverTimezone} ({serverTimeOffset}), the server&apos;s own clock.
    </p>
  )
}

/**
 * A time of day and the weekdays it runs on. Backup schedules, automatic Docker
 * cleanup and ScheduleModeFields' set-time half all use it (agent-os-27xld).
 */
export function ScheduleTimeDaysFields({
  time,
  onTimeChange,
  days,
  onDaysChange,
  serverTimezone,
  serverTimeOffset,
  idPrefix,
}: ScheduleTimeDaysFieldsProps) {
  const toggleDay = (value: number) => {
    const selected = days.includes(value)
    // Refuse to empty the set: a scheduled run with no days never fires.
    if (selected && days.length === 1) return
    const next = selected ? days.filter((d) => d !== value) : [...days, value]
    // Ascending Go ints, so the emitted array is canonical regardless of click order.
    onDaysChange(next.sort((a, b) => a - b))
  }

  return (
    <div className="space-y-4">
      <div className="space-y-2">
        <Label htmlFor={`${idPrefix}-time`}>Time of day</Label>
        <Input
          id={`${idPrefix}-time`}
          type="time"
          value={time}
          onChange={(e) => onTimeChange(e.target.value)}
          className="max-w-[10rem]"
        />
      </div>

      <div className="space-y-2">
        <Label id={`${idPrefix}-days-label`}>Days</Label>
        <div
          role="group"
          aria-labelledby={`${idPrefix}-days-label`}
          className="flex flex-wrap gap-2"
        >
          {WEEKDAYS.map((day) => {
            const selected = days.includes(day.value)
            return (
              <Button
                key={day.value}
                type="button"
                id={`${idPrefix}-day-${day.value}`}
                aria-label={day.label}
                aria-pressed={selected}
                variant={selected ? 'default' : 'outline'}
                size="sm"
                className="w-14"
                onClick={() => toggleDay(day.value)}
              >
                {day.short}
              </Button>
            )
          })}
        </div>
        <p className="text-xs text-muted-foreground">Pick at least one day.</p>
      </div>

      <ServerTimezoneNote serverTimezone={serverTimezone} serverTimeOffset={serverTimeOffset} />
    </div>
  )
}

export interface ScheduleModeFieldsProps extends ScheduleTimeDaysFieldsProps {
  mode: 'interval' | 'scheduled'
  onModeChange: (mode: 'interval' | 'scheduled') => void
  intervalLabel: string
  /** Give this node the id `${idPrefix}-interval` so intervalLabel labels it. */
  intervalControl: ReactNode
}

/**
 * A choice between "every so often" and a set time. Only the update apply
 * schedule still offers both; backups and cleanup run at a set time only and
 * use ScheduleTimeDaysFields directly.
 */
export function ScheduleModeFields({
  mode,
  onModeChange,
  intervalLabel,
  intervalControl,
  ...timeDays
}: ScheduleModeFieldsProps) {
  const { idPrefix } = timeDays
  return (
    <div className="space-y-4">
      <div className="space-y-2">
        <Label id={`${idPrefix}-mode-label`}>Schedule</Label>
        <div
          role="radiogroup"
          aria-labelledby={`${idPrefix}-mode-label`}
          className="flex flex-wrap gap-2"
        >
          <Button
            type="button"
            id={`${idPrefix}-mode-interval`}
            role="radio"
            aria-checked={mode === 'interval'}
            variant={mode === 'interval' ? 'default' : 'outline'}
            size="sm"
            onClick={() => onModeChange('interval')}
          >
            Every so often
          </Button>
          <Button
            type="button"
            id={`${idPrefix}-mode-scheduled`}
            role="radio"
            aria-checked={mode === 'scheduled'}
            variant={mode === 'scheduled' ? 'default' : 'outline'}
            size="sm"
            onClick={() => onModeChange('scheduled')}
          >
            At a set time
          </Button>
        </div>
      </div>

      {mode === 'interval' && (
        <>
          <div className="space-y-2">
            <Label htmlFor={`${idPrefix}-interval`}>{intervalLabel}</Label>
            {intervalControl}
          </div>
          <ServerTimezoneNote
            serverTimezone={timeDays.serverTimezone}
            serverTimeOffset={timeDays.serverTimeOffset}
          />
        </>
      )}

      {mode === 'scheduled' && <ScheduleTimeDaysFields {...timeDays} />}
    </div>
  )
}
