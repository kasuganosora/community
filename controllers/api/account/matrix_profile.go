package account

import (
	"context"

	"github.com/kasuganosora/community/matrix/homeserver"
	"github.com/kasuganosora/community/models"
)

// propagateMatrixAccountProfile is the homeserver hook. Tests replace it.
var propagateMatrixAccountProfile = homeserver.PropagateLocalAccountProfile

// notifyMatrixAccountProfile asks Matrix to publish a display name or avatar
// change. The web response is already committed; Matrix being disabled,
// uninitialized, or failing must not change that outcome.
func notifyMatrixAccountProfile(ctx context.Context, account *models.Account, displayNameChanged, avatarChanged bool) {
	defer func() { _ = recover() }()
	if !displayNameChanged && !avatarChanged {
		return
	}
	propagateMatrixAccountProfile(ctx, account, displayNameChanged, avatarChanged)
}
