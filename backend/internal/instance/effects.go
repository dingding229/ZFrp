package instance

import "context"

type effectsKey struct{}
type effects struct {
	preview   bool
	callbacks []func()
}

// WithTransactionEffects scopes deployment notifications to the caller’s transaction.
// Run the returned function only after commit. A preview suppresses side effects.
func WithTransactionEffects(ctx context.Context, preview bool) (context.Context, func()) {
	e := &effects{preview: preview}
	return context.WithValue(ctx, effectsKey{}, e), func() {
		callbacks := e.callbacks
		e.callbacks = nil
		for _, f := range callbacks {
			f()
		}
	}
}

func IsPreview(ctx context.Context) bool {
	e, _ := ctx.Value(effectsKey{}).(*effects)
	return e != nil && e.preview
}

func AfterCommit(ctx context.Context, f func()) {
	e, _ := ctx.Value(effectsKey{}).(*effects)
	if e == nil {
		f()
		return
	}
	if !e.preview {
		e.callbacks = append(e.callbacks, f)
	}
}
