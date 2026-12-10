package zcode

import (
	"context"
	"net/http"

	sdk "github.com/yetone/magpie/pkg/extension"
)

// answeredError is a dispatch failure that followed the vendor's answer to the
// last send. The transport carried the request; classifying that answer, the
// host's recovery of it or preparing its replay is what failed.
type answeredError struct{ error }

func (failure *answeredError) Unwrap() error { return failure.error }

func (owner *module) paidDispatch(ctx context.Context, stream *sdk.Stream, proxy string, outbound *http.Request) (*http.Response, error) {
	return owner.policyDispatch(ctx, stream, proxy, outbound, "paid-messages", nil, nil)
}
