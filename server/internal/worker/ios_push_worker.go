package worker

import (
	"context"
	"time"

	"go.uber.org/zap"

	"morde/server/internal/app"
)

// RunIOSPush independently drains the durable per-installation notification
// cursor. The notification worker and user-facing publication never depend on it.
func RunIOSPush(ctx context.Context, service *app.IOSPushService, logger *zap.Logger) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		for range 24 {
			if ctx.Err() != nil {
				return
			}
			processed, err := service.ProcessOne(ctx)
			if err != nil {
				logger.Warn("iOS push work could not be processed", zap.Error(err))
				break
			}
			if !processed {
				break
			}
		}
	}
}
