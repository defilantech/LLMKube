/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
)

// WalkRequestText calls fn with each decoded textual value in the request
// body: every JSON string token (object keys included) and numeric literal
// for a JSON body, or every non-file form field value for multipart/form-data.
// HTTP headers are not included. The values are emitted individually so the
// detector does not allocate one combined copy unless a guardrails callout
// needs the joined text.
func WalkRequestText(body []byte, contentType string, fn func(string)) error {
	mediaType, params, _ := mime.ParseMediaType(contentType)
	if mediaType == "multipart/form-data" {
		boundary := params["boundary"]
		if boundary == "" {
			return errors.New("multipart/form-data body has no boundary")
		}
		mr := multipart.NewReader(bytes.NewReader(body), boundary)
		for {
			part, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			// A part carrying a filename is an uploaded file, not textual
			// request content.
			if part.FileName() != "" {
				_ = part.Close()
				continue
			}
			val, err := io.ReadAll(part)
			_ = part.Close()
			if err != nil {
				return err
			}
			fn(string(val))
		}
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch v := tok.(type) {
		case string:
			fn(v)
		case json.Number:
			fn(v.String())
		}
	}
}
