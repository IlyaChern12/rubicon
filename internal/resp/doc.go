// Package resp implements a streaming RESP2/RESP3 reader and writer with
// message size limits. Requests are read into reusable buffers and replies
// can be forwarded as raw frames, so the proxy path does not allocate per
// command.
package resp
