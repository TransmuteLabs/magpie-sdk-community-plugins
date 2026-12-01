package devin

import (
	"context"
	"errors"
	"time"

	codec "github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/codec"
	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/outbound"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func emitDiagnostic(ctx context.Context, stream *sdk.Stream, value sdk.Diagnostic) {
	if stream == nil || ctx.Err() != nil {
		return
	}
	bounded, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	var result sdk.DiagnosticResult
	_ = stream.HostCall(bounded, sdk.MethodDiagnosticEmit, value, &result)
}

func finishDiagnostic(ctx context.Context, stream *sdk.Stream, started time.Time, code, phase string, status int, failure error) {
	value := sdk.Diagnostic{Level: "info", Code: code + ".completed", Phase: phase, Status: status,
		Millis: min(time.Since(started).Milliseconds(), 24*60*60*1000)}
	if failure != nil {
		value.Level, value.Code = "warn", code+".failed"
		if errors.Is(failure, context.Canceled) || ctx.Err() != nil {
			value.Code = code + ".cancelled"
		} else if phase == "native.remote_error" {
			terminalCode := "unknown"
			var scoped *sdk.Error
			if errors.As(failure, &scoped) {
				if safe := outbound.SafeResponseCode(scoped.Code); safe != "" {
					terminalCode = safe
				}
			}
			value.Code += "." + terminalCode
		}
	}
	emitDiagnostic(ctx, stream, value)
}

func observeNativeLimitRefusal(ctx context.Context, stream *sdk.Stream, err error) {
	var failure *outbound.Error
	var terminal *codec.NativeError
	if !errors.As(err, &failure) || failure.Facts == nil || failure.Code != "resource_exhausted" ||
		!errors.As(err, &terminal) || terminal.Failure == nil {
		return
	}
	var reason string
	switch {
	case terminal.DataBeforeTerminal:
		reason = "after_data"
	case !terminal.Failure.Complete:
		reason = "invalid_envelope"
	case terminal.Failure.HasDetails():
		reason = "unverified_details"
	case !terminal.BeforeEffect:
		reason = "unrecognized_limit"
	case !failure.Facts.Complete:
		reason = "invalid_retry_facts"
	default:
		return
	}
	emitDiagnostic(ctx, stream, sdk.Diagnostic{Level: "warn", Code: "devin.execute.refusal." + reason,
		Phase: "native.refusal_evidence", Status: failure.Facts.Status})
}
