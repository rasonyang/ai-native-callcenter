// SPDX-License-Identifier: Apache-2.0

package agents

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// UserStatusForAgent reports the status of the account behind an agent
// identity. The phone credential service asks this at issuance: an agent whose
// account is suspended must not receive a new credential, whichever credential
// authenticated the request.
//
// An unknown agent is empty rather than an error, so the caller keeps reporting
// the absent phone it always did; a store failure is returned so the caller
// refuses rather than issuing a credential on a status it could not read.
func (s *Service) UserStatusForAgent(ctx context.Context, agentID uuid.UUID) (string, error) {
	profile, err := s.store.AgentProfile(ctx, agentID)
	if err != nil {
		if errors.Is(err, ErrUnknownAgent) {
			return "", nil
		}
		return "", err
	}
	return profile.UserStatus, nil
}
