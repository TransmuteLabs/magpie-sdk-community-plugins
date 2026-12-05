package desktop

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"

	codec "github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/codec"
)

func orderStockCLIResponse(response *http.Response, selected string) error {
	body, err := readStockCLICatalog(response)
	if err != nil {
		return err
	}
	body, err = codec.OrderCLIModelCatalog(body, selected)
	if err != nil {
		return err
	}
	if err := response.Body.Close(); err != nil {
		return err
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	response.ContentLength = int64(len(body))
	response.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

func readStockCLICatalog(response *http.Response) ([]byte, error) {
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || err != nil || mediaType != "application/proto" ||
		len(response.Header.Values("Content-Type")) != 1 || !validEncoding(response.Header, false, false) {
		return nil, errors.New("expected an uncompressed stock CLI model catalog")
	}
	const maxCatalog = 16 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, maxCatalog+1))
	if err != nil || len(body) > maxCatalog {
		return nil, errors.New("could not read bounded stock CLI model catalog")
	}
	return body, nil
}
