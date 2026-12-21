//go:build !darwin && !windows && !linux

package autostart

import "errors"

func supported() bool { return false }

func status() (Status, error) { return Status{}, nil }

func enable(string) error {
	return errors.New("이 운영체제에서는 자동 실행 등록을 지원하지 않아요")
}

func disable() error { return nil }
