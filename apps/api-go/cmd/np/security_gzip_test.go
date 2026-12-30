package main

import (
	"compress/gzip"
	"io"
)

type gzipCloser struct {
	w *gzip.Writer
}

func newGzipWriter(dst io.Writer) *gzipCloser     { return &gzipCloser{w: gzip.NewWriter(dst)} }
func (g *gzipCloser) Write(p []byte) (int, error) { return g.w.Write(p) }
func (g *gzipCloser) Close() error                { return g.w.Close() }
