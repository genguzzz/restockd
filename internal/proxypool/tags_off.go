//go:build !(with_quic && with_utls)

package proxypool

// TagsEnabled reports whether the binary was built with BuildTags.
const TagsEnabled = false
