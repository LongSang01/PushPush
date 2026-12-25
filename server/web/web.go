package web

import (
	"embed"
	"io/fs"
)

//go:embed dist
var dist embed.FS

// DistFS 返回编译进二进制的前端静态资源目录。
func DistFS() fs.FS {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err)
	}
	return sub
}
