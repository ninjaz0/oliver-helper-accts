//go:build !(darwin || linux)

package agent

import "errors"

func spawnBundleSwapper([]string) error {
	return errors.New("当前平台不支持应用内更新")
}
