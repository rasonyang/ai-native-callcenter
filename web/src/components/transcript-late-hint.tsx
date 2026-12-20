import { useTranslation } from 'react-i18next'

/** A small marker on a line whose transcript arrived after the reaction to it. */
export function TranscribedLateHint() {
  const { t } = useTranslation()
  return (
    <span className="ml-1 whitespace-nowrap text-xs text-muted-foreground">
      · {t('transcript.transcribedLate')}
    </span>
  )
}
