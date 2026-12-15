import { createFileRoute } from '@tanstack/react-router'

import { CallDetail } from '@/components/call-detail'
import { requireRole } from '@/lib/guards'

/** One finished call: its facts, its recordings, and the words spoken. */
export const Route = createFileRoute('/_app/admin/cdr/$callId')({
  beforeLoad: ({ context }) => requireRole(context.user, 'ADMIN', 'SUPERVISOR'),
  component: AdminCallDetail,
})

function AdminCallDetail() {
  const { callId } = Route.useParams()
  return <CallDetail callId={callId} />
}
