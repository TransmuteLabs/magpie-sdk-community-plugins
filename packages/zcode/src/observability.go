package zcode

import (
	"context"
	"errors"
	"time"

	sdk "github.com/yetone/magpie/pkg/extension"
)

// reportDiagnostic sends one bounded diagnostic to the host and never lets a
// slow or rejected sink change the outcome of the call.
func reportDiagnostic(ctx context.Context, stream *sdk.Stream, diagnostic sdk.Diagnostic) {
	observeCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	var receipt sdk.DiagnosticResult
	_ = stream.HostCall(observeCtx, sdk.MethodDiagnosticEmit, diagnostic, &receipt)
}

func diagnosticHandler(phase string, handler sdk.Handler) sdk.Handler {
	return func(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
		started := time.Now()
		result, err := handler(ctx, call, stream)
		if ctx.Err() != nil {
			return result, err
		}
		diagnostic := sdk.Diagnostic{Level: "info", Code: phase + ".completed", Phase: phase,
			Millis: min(time.Since(started).Milliseconds(), int64(24*time.Hour/time.Millisecond))}
		if phase == "execute" {
			diagnostic.Code = "execution.completed"
		}
		if execution, valid := result.(sdk.ExecuteResult); valid {
			diagnostic.Status = execution.Status
			if execution.Status >= 400 {
				diagnostic.Level, diagnostic.Code = "warn", "execution.rejected"
			}
		}
		if err != nil {
			diagnostic.Level, diagnostic.Code = "warn", phase+".failed"
			var failure *sdk.Error
			if errors.As(err, &failure) && failure.Outcome == "uncertain" {
				diagnostic.Code = phase + ".uncertain"
			}
		}
		if usage, valid := result.(sdk.UsageResult); valid && usage.ReadDeferred {
			diagnostic.Level, diagnostic.Code = "debug", "usage.deferred"
		}
		reportDiagnostic(ctx, stream, diagnostic)
		return result, err
	}
}
