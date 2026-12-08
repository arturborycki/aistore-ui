package inspect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/arturborycki/aistore-ui/backend/internal/aistor"
	"github.com/arturborycki/aistore-ui/backend/internal/apierr"
	"github.com/arturborycki/aistore-ui/backend/internal/session"
)

// handleFooter serves GET …/t/{table}/statistics-footer?path=<statistics-path>:
// the decoded footer of one Puffin statistics file. Only a file registered
// in the table's `statistics` metadata and lying under the table location is
// read; the footer size recorded there is checked before anything is read,
// and the footer is fetched with one range request using the caller's own
// credentials.
func (a *API) handleFooter(w http.ResponseWriter, req *http.Request) {
	path := req.URL.Query().Get("path")
	if path == "" || len(path) > 4096 {
		apierr.Write(w, http.StatusBadRequest, "ValidationError", "path must name a statistics file")
		return
	}
	cluster, client, _, body, ok := a.loadTable(w, req)
	if !ok {
		return
	}
	ts, err := ParseStatistics(body)
	if err != nil {
		apierr.Write(w, http.StatusBadGateway, "MetadataUnreadable", err.Error())
		return
	}
	sf, found := ts.Find(path)
	if !found {
		apierr.Write(w, http.StatusNotFound, "NoSuchStatisticsFile", "the table metadata lists no statistics file at this path")
		return
	}
	if !under(ts.Location, path) {
		apierr.Write(w, http.StatusUnprocessableEntity, "OutsideTableLocation", "the statistics file is outside the table location")
		return
	}
	if err := CheckFooterRange(sf.FileSize, sf.FooterSize); err != nil {
		apierr.Write(w, http.StatusUnprocessableEntity, "InvalidStatisticsFile", err.Error())
		return
	}
	bucket, key, _ := SplitS3(path)
	ctx, cancel := context.WithTimeout(req.Context(), a.Timeout)
	defer cancel()
	rng := fmt.Sprintf("bytes=%d-%d", sf.FileSize-sf.FooterSize, sf.FileSize-1)
	o, err := a.Deps.Upstream(req.WithContext(ctx), cluster, func(c *session.Credentials) (*http.Response, error) {
		return client.DoObject(ctx, c, &aistor.ObjectRequest{Method: http.MethodGet, Bucket: bucket, Key: key, Header: http.Header{"Range": {rng}}, RequestID: a.Deps.RequestID(req)})
	})
	if err != nil {
		writeFetchErr(w, err)
		return
	}
	defer o.Body.Close()
	switch o.StatusCode {
	case http.StatusPartialContent:
	case http.StatusRequestedRangeNotSatisfiable:
		apierr.Write(w, http.StatusUnprocessableEntity, "InvalidStatisticsFile", fmt.Sprintf("the file is smaller than the %d bytes the table metadata records", sf.FileSize))
		return
	case http.StatusOK:
		apierr.Write(w, http.StatusBadGateway, "ManifestUnavailable", "the storage did not honour the range request for the footer")
		return
	default:
		writeFetchErr(w, &objectError{status: o.StatusCode, bucket: bucket, key: key})
		return
	}
	raw, err := io.ReadAll(io.LimitReader(o.Body, sf.FooterSize+1))
	if err != nil {
		writeFetchErr(w, err)
		return
	}
	if int64(len(raw)) != sf.FooterSize {
		apierr.Write(w, http.StatusUnprocessableEntity, "InvalidStatisticsFile", fmt.Sprintf("read %d footer bytes, the table metadata records %d", len(raw), sf.FooterSize))
		return
	}
	footer, err := ParsePuffinFooter(raw, sf.FileSize)
	if err != nil {
		if errors.Is(err, ErrBadFooter) {
			apierr.Write(w, http.StatusUnprocessableEntity, "InvalidStatisticsFile", err.Error())
		} else {
			apierr.Write(w, http.StatusBadGateway, "ManifestUnreadable", err.Error())
		}
		return
	}
	if total, ok := rangeTotal(o.Header.Get("Content-Range")); ok && total != sf.FileSize {
		footer.Problems = append(footer.Problems, fmt.Sprintf("the file is %d bytes, the table metadata records %d", total, sf.FileSize))
	}
	writeJSON(w, footer)
}

// rangeTotal returns the complete length from a Content-Range header
// ("bytes a-b/total"); ok is false when it is absent or unknown ("*").
func rangeTotal(h string) (int64, bool) {
	_, total, found := strings.Cut(h, "/")
	if !found {
		return 0, false
	}
	n, err := strconv.ParseInt(total, 10, 64)
	return n, err == nil
}
