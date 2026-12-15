import { createFileRoute } from '@tanstack/react-router'

import { CallDetail } from '@/components/call-detail'
import { requireRole } from '@/lib/guards'

/**
 * One of the agent's own finished calls: the same detail a supervisor's page
 * renders, with the server deciding whether this call was theirs.
 */
export const Route = createFileRoute('/_app/agent/calls/$callId')({
  beforeLoad: ({ context }) => requireRole(context.user, 'AGENT'),
  component: AgentCallDetail,
})

function AgentCallDetail() {
  const { callId } = Route.useParams()
  return <CallDetail callId={callId} />
}
