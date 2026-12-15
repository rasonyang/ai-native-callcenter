import { createFileRoute } from '@tanstack/react-router'
import { useTranslation } from 'react-i18next'
import { useState } from 'react'
import { KeyRound, Pencil, Phone, Plus, Trash2 } from 'lucide-react'
import { Popover } from 'radix-ui'

import { PageHeader } from '@/components/page-header'
import { Field, Input, RecordDialog, Select, useRecordForm } from '@/components/record-dialog'
import { CellText, DataTable, TBody, THead, TableMessage, Td, Th, Tr } from '@/components/table'
import { Button } from '@/components/ui/button'
import { ApiError, type Role } from '@/lib/api'
import { describeError, fieldErrorText } from '@/lib/errors'
import { requireRole } from '@/lib/guards'
import {
  needsPhone, useDeleteAgent, useUserMutations, useUsers, type User, type UserDraft,
} from '@/lib/users'

/**
 * The people who use this product, and what each of them was given.
 *
 * Creating an account is the one action here that writes three things: the
 * account, the ACD identity of somebody who takes calls, and the phone they
 * take them at. An administrator gets only the first — they are a user but not
 * an agent, and the roster is not a list of everyone with a login.
 *
 * The phone's number is allocated, never chosen: an operator adding a
 * supervisor is not deciding on 1042, they are asking for a desk.
 */
export const Route = createFileRoute('/_app/admin/users')({
  beforeLoad: ({ context }) => requireRole(context.user, 'ADMIN'),
  component: UsersAdmin,
})

const ROLES: Role[] = ['AGENT', 'SUPERVISOR', 'ADMIN']

function UsersAdmin() {
  const { t } = useTranslation()
  const { data, isPending, isError, error } = useUsers()
  const { create, update, assignPhone, resetPassword } = useUserMutations()
  const [editing, setEditing] = useRecordForm<UserDraft>(create, update)
  const [resetting, setResetting] = useState<User | null>(null)
  const [newPassword, setNewPassword] = useState('')

  const rows = data?.items ?? []
  const isNew = editing !== null && !editing.userId
  const saving = create.isPending || update.isPending
  const saveError = create.isError ? create.error : update.isError ? update.error : undefined

  const submit = () => {
    if (!editing) return
    const username = (editing.username ?? '').trim()
    const displayName = (editing.displayName ?? '').trim() || username
    const role = (editing.role ?? 'AGENT') as Role

    if (editing.userId) {
      update.mutate(
        {
          userId: editing.userId,
          // An update replaces the whole account. The dialog has no locale
          // field, so it sends back the one it read rather than clearing it
          // (#289).
          body: {
            username,
            displayName,
            role,
            status: editing.status ?? 'ACTIVE',
            locale: editing.locale,
          },
        },
        { onSuccess: () => setEditing(null) },
      )
      return
    }
    create.mutate(
      { username, displayName, role, password: editing.password ?? '' },
      { onSuccess: () => setEditing(null) },
    )
  }

  return (
    <>
      <PageHeader
        title={t('nav.users')}
        description={t('users.hint')}
        actions={
          <Button size="sm" onClick={() => setEditing({ role: 'AGENT', status: 'ACTIVE' })}>
            <Plus />
            {t('users.newUser')}
          </Button>
        }
      />

      <DataTable>
        <THead>
          <Th>{t('users.username')}</Th>
          <Th>{t('users.displayName')}</Th>
          <Th>{t('users.role')}</Th>
          <Th>{t('users.status')}</Th>
          <Th>{t('users.extension')}</Th>
          <Th align="right" />
        </THead>
        <TBody>
          {isPending && <TableMessage colSpan={6}>{t('common.loading')}</TableMessage>}
          {isError && <TableMessage colSpan={6}>{describeError(error, t)}</TableMessage>}
          {!isPending && !isError && rows.length === 0 && (
            <TableMessage colSpan={6}>{t('users.noUsers')}</TableMessage>
          )}
          {rows.map((user) => (
            <Tr key={user.userId}>
              <Td className="font-medium">
                <CellText maxWidth="max-w-48" minWidth="min-w-upto-24">{user.username}</CellText>
              </Td>
              <Td className="text-muted-foreground">
                <CellText maxWidth="max-w-48" minWidth="min-w-upto-32">{user.displayName}</CellText>
              </Td>
              <Td>{t(`roles.${user.role}`)}</Td>
              <Td>
                <span
                  className="flex items-center gap-1.5 text-sm"
                  style={
                    user.status === 'SUSPENDED'
                      ? { color: 'var(--state-breach)' }
                      : undefined
                  }
                >
                  {t(`users.statuses.${user.status}`)}
                </span>
              </Td>
              <Td className="tabular">
                {/* Absent, not blank: an administrator has no phone because
                    they take no calls, which is different from a phone that
                    was unbound. */}
                {user.extensionNumber ? (
                  <CellText maxWidth="max-w-40" minWidth="min-w-upto-16">{user.extensionNumber}</CellText>
                ) : (
                  <span className="flex flex-wrap items-center gap-x-2 gap-y-1">
                    <span className="text-muted-foreground">{t('users.noPhone')}</span>
                    {/* A call-taking account with no phone cannot sign in.
                        Saving it unchanged is what gives it one, from the
                        extension pool; nobody picks the number. */}
                    {needsPhone(user) && (
                      <Button
                        size="sm"
                        variant="outline"
                        disabled={assignPhone.isPending}
                        onClick={() => assignPhone.mutate(user)}
                      >
                        <Phone />
                        {t('users.assignPhone')}
                      </Button>
                    )}
                  </span>
                )}
                {assignPhone.isError && assignPhone.variables?.userId === user.userId && (
                  <span
                    role="alert"
                    className="block text-xs"
                    style={{ color: 'var(--state-breach)' }}
                  >
                    {describeError(assignPhone.error, t)}
                  </span>
                )}
              </Td>
              <Td align="right">
                <span className="flex justify-end gap-1">
                  <Button
                    size="icon-sm"
                    variant="ghost"
                    title={t('users.resetPassword')}
                    onClick={() => {
                      setResetting(user)
                      setNewPassword('')
                    }}
                  >
                    <KeyRound />
                  </Button>
                  <Button
                    size="icon-sm"
                    variant="ghost"
                    title={t('common.edit')}
                    onClick={() => setEditing({ ...user })}
                  >
                    <Pencil />
                  </Button>
                  {user.agentId && <DeleteAgentButton user={user} />}
                </span>
              </Td>
            </Tr>
          ))}
        </TBody>
      </DataTable>

      <RecordDialog
        open={editing !== null}
        onOpenChange={(open) => !open && setEditing(null)}
        title={isNew ? t('users.newUser') : t('users.editUser')}
        isSaving={saving}
        error={saveError ? describeError(saveError, t) : undefined}
        onSubmit={submit}
      >
        <Field label={t('users.username')} error={fieldErrorText(saveError, 'username', t)} hint={isNew ? t('users.usernameHint') : undefined}>
          <Input
            value={editing?.username ?? ''}
            onChange={(e) => setEditing({ ...editing, username: e.target.value })}
          />
        </Field>
        <Field label={t('users.displayName')}>
          <Input
            value={editing?.displayName ?? ''}
            onChange={(e) => setEditing({ ...editing, displayName: e.target.value })}
          />
        </Field>
        <Field label={t('users.role')} error={fieldErrorText(saveError, 'role', t)} hint={isNew ? t('users.roleHint') : undefined}>
          <Select
            value={editing?.role ?? 'AGENT'}
            onChange={(role) => setEditing({ ...editing, role: role as Role })}
            options={ROLES.map((role) => ({ value: role, label: t(`roles.${role}`) }))}
          />
        </Field>
        {isNew ? (
          <Field label={t('users.initialPassword')} error={fieldErrorText(saveError, 'password', t)} hint={t('users.passwordHint')}>
            <Input
              type="password"
              autoComplete="new-password"
              value={editing?.password ?? ''}
              onChange={(e) => setEditing({ ...editing, password: e.target.value })}
            />
          </Field>
        ) : (
          <Field label={t('users.status')} error={fieldErrorText(saveError, 'status', t)} hint={t('users.statusHint')}>
            <Select
              value={editing?.status ?? 'ACTIVE'}
              onChange={(status) =>
                setEditing({ ...editing, status: status as User['status'] })
              }
              options={(['ACTIVE', 'SUSPENDED'] as const).map((status) => ({
                value: status,
                label: t(`users.statuses.${status}`),
              }))}
            />
          </Field>
        )}
      </RecordDialog>

      <RecordDialog
        open={resetting !== null}
        onOpenChange={(open) => !open && setResetting(null)}
        title={t('users.resetTitle', { username: resetting?.username ?? '' })}
        submitLabel={t('users.resetPassword')}
        isSaving={resetPassword.isPending}
        error={resetPassword.isError ? describeError(resetPassword.error, t) : undefined}
        onSubmit={() => {
          if (!resetting) return
          resetPassword.mutate(
            { userId: resetting.userId, password: newPassword },
            { onSuccess: () => setResetting(null) },
          )
        }}
      >
        <p className="text-xs text-muted-foreground">{t('users.resetHint')}</p>
        <Field label={t('users.newPassword')} error={fieldErrorText(resetPassword.error, 'password', t)} hint={t('users.passwordHint')}>
          <Input
            type="password"
            autoComplete="new-password"
            value={newPassword}
            onChange={(e) => setNewPassword(e.target.value)}
          />
        </Field>
      </RecordDialog>
    </>
  )
}

/**
 * Removes the agent identity from an account. The delete is refused while the
 * agent is signed in, and that refusal (409) is rendered in the confirmation
 * as the instruction it is — sign out first, then delete — rather than the
 * generic conflict sentence.
 */
function DeleteAgentButton({ user }: { user: User }) {
  const { t } = useTranslation()
  const deleteAgent = useDeleteAgent()
  const [open, setOpen] = useState(false)

  const close = () => {
    setOpen(false)
    deleteAgent.reset()
  }

  return (
    <Popover.Root
      open={open}
      onOpenChange={(next) => {
        if (!next) close()
        else setOpen(true)
      }}
    >
      <Popover.Trigger asChild>
        <Button size="icon-sm" variant="ghost" title={t('admin.deleteAgent')}>
          <Trash2 />
        </Button>
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Content
          align="end"
          sideOffset={4}
          className="z-50 w-72 rounded-md border bg-popover p-3 text-sm shadow-md"
        >
          <p className="mb-3 text-xs text-muted-foreground wrap-anywhere">
            {t('admin.deleteAgentConfirm', { name: user.displayName })}
          </p>
          {deleteAgent.isError && (
            <p
              role="alert"
              className="mb-3 text-xs"
              style={{ color: 'var(--state-breach)' }}
            >
              {deleteAgent.error instanceof ApiError && deleteAgent.error.status === 409
                ? t('admin.deleteAgentSignedIn')
                : describeError(deleteAgent.error, t)}
            </p>
          )}
          <div className="flex justify-end gap-2">
            <Button size="sm" variant="ghost" onClick={close}>
              {t('common.cancel')}
            </Button>
            <Button
              size="sm"
              variant="destructive"
              disabled={deleteAgent.isPending}
              onClick={() => {
                if (!user.agentId) return
                deleteAgent.mutate(user.agentId, { onSuccess: () => setOpen(false) })
              }}
            >
              {t('common.delete')}
            </Button>
          </div>
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>
  )
}
