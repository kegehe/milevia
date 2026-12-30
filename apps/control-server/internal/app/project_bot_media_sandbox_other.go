//go:build !windows

package app

import (
	"context"
	"errors"
)

func projectBotRecordingDecoder(_, _, _ string) (func(context.Context, ...string) ([]byte, error), func(), error) {
	return nil, nil, errors.New("项目 Bot 的录屏解码需要 Windows AppContainer")
}
