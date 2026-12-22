package proxy

import (
	"bytes"
	"fmt"
	"strings"
	"sync"

	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
)

type providerRequestCompression string

const (
	providerRequestCompressionNone providerRequestCompression = ""
	providerRequestCompressionGzip providerRequestCompression = "gzip"
	providerRequestCompressionZstd providerRequestCompression = "zstd"

	providerRequestCompressionMinBytes = 4 << 10
)

var (
	providerRequestZstdEncoder = sync.OnceValues(func() (*zstd.Encoder, error) {
		return zstd.NewWriter(nil, zstd.WithLowerEncoderMem(true))
	})
	providerRequestGzipWriterPool = sync.Pool{New: func() any { return gzip.NewWriter(nil) }}
)

func configuredProviderRequestCompression(kind providerType, value string) (providerRequestCompression, error) {
	compression := providerRequestCompression(strings.TrimSpace(value))
	switch compression {
	case providerRequestCompressionNone:
		return compression, nil
	case providerRequestCompressionGzip, providerRequestCompressionZstd:
	default:
		return "", fmt.Errorf("unsupported request_compression %q; use gzip or zstd", value)
	}
	switch kind {
	case providerTypeOpenAICodex, providerTypeOpenAICompatible, providerTypeAnthropicCompatible:
		return compression, nil
	default:
		return "", fmt.Errorf("request_compression is not supported for %s providers", kind)
	}
}

func (c providerRequestCompression) compress(body []byte) ([]byte, bool, error) {
	if c == providerRequestCompressionNone || len(body) < providerRequestCompressionMinBytes {
		return body, false, nil
	}
	var compressed []byte
	switch c {
	case providerRequestCompressionZstd:
		encoder, err := providerRequestZstdEncoder()
		if err != nil {
			return nil, false, err
		}
		compressed = encoder.EncodeAll(body, make([]byte, 0, len(body)/4))
	case providerRequestCompressionGzip:
		var buffer bytes.Buffer
		buffer.Grow(len(body) / 4)
		writer := providerRequestGzipWriterPool.Get().(*gzip.Writer)
		defer providerRequestGzipWriterPool.Put(writer)
		writer.Reset(&buffer)
		if _, err := writer.Write(body); err != nil {
			return nil, false, err
		}
		if err := writer.Close(); err != nil {
			return nil, false, err
		}
		compressed = buffer.Bytes()
	default:
		return nil, false, fmt.Errorf("unsupported request compression %q", c)
	}
	if len(compressed) >= len(body) {
		return body, false, nil
	}
	return compressed, true, nil
}
