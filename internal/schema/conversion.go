package schema

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"unicode/utf8"
)

const ConversionBytes = 256 << 10

const conversionNodes = 32768
const conversionDepth = 48

const xmlAttributesPerElement = 128

// The encoder can declare one prefix per attribute and set or reset the default namespace.
const xmlNamespaceDeclarationsPerElement = xmlAttributesPerElement + 1

func DecodeFormat(format string, data []byte) (any, error) {
	if len(data) > ConversionBytes || !utf8.Valid(data) {
		return nil, errors.New("input exceeds the conversion limit or contains invalid UTF-8")
	}
	switch format {
	case "json":
		var document any
		d := json.NewDecoder(bytes.NewReader(data))
		d.UseNumber()
		if err := d.Decode(&document); err != nil || d.Decode(new(any)) != io.EOF {
			return nil, errors.New("invalid JSON document")
		}
		remaining := conversionNodes
		if err := checkDocument(document, &remaining, 0); err != nil {
			return nil, err
		}
		return document, nil
	case "form":
		form, err := url.ParseQuery(string(data))
		if err != nil || bytes.Count(data, []byte("&")) >= conversionNodes {
			return nil, errors.New("invalid or oversized form")
		}
		for key, list := range form {
			if !utf8.ValidString(key) {
				return nil, errors.New("invalid UTF-8 form field name")
			}
			for _, value := range list {
				if !utf8.ValidString(value) {
					return nil, errors.New("invalid UTF-8 form field")
				}
			}
		}
		return map[string][]string(form), nil
	case "csv":
		reader := csv.NewReader(bytes.NewReader(data))
		reader.FieldsPerRecord = -1
		rows := make([][]string, 0)
		fields := 0
		for {
			row, err := reader.Read()
			if err == io.EOF {
				return rows, nil
			}
			if err != nil {
				return nil, errors.New("invalid CSV document")
			}
			fields += len(row)
			if fields > conversionNodes {
				return nil, errors.New("too many CSV fields")
			}
			rows = append(rows, row)
		}
	case "xml":
		return decodeXML(data)
	default:
		return nil, errors.New("unsupported format")
	}
}

// CSV uses arrays of records. Form uses an object of string arrays. XML uses
// element objects with ordered mixed content and repeated children.
func EncodeFormat(format string, value any) (string, error) {
	remaining := conversionNodes
	if err := checkDocument(value, &remaining, 0); err != nil {
		return "", err
	}
	wire, err := json.Marshal(value)
	if err != nil || len(wire) > ConversionBytes {
		return "", errors.New("result exceeds the conversion limit or cannot be encoded")
	}
	var buf bytes.Buffer
	switch format {
	case "json":
		return string(wire), nil
	case "form":
		var fields map[string][]string
		if err := json.Unmarshal(wire, &fields); err != nil || fields == nil {
			return "", errors.New("form output requires an object of string arrays")
		}
		buf.WriteString(url.Values(fields).Encode())
	case "csv":
		var rows [][]string
		if err := json.Unmarshal(wire, &rows); err != nil || rows == nil {
			return "", errors.New("CSV output requires an array of string arrays")
		}
		w := csv.NewWriter(&buf)
		for _, row := range rows {
			if len(row) == 0 {
				return "", errors.New("CSV records require at least one field")
			}
			if len(row) == 1 && row[0] == "" {
				w.Flush()
				buf.WriteString("\"\"\n")
			} else if err := w.Write(row); err != nil {
				return "", errors.New("CSV encoding failed")
			}
		}
		w.Flush()
		if err := w.Error(); err != nil {
			return "", errors.New("CSV encoding failed")
		}
	case "xml":
		var root xmlElement
		if err := json.Unmarshal(wire, &root); err != nil {
			return "", errors.New("XML output requires an element object")
		}
		e := xml.NewEncoder(&buf)
		if err := encodeXML(e, root, "", 0); err != nil {
			return "", err
		}
		if err := e.Close(); err != nil {
			return "", errors.New("XML encoding failed")
		}
	default:
		return "", errors.New("unsupported format")
	}
	if buf.Len() > ConversionBytes {
		return "", errors.New("encoded result exceeds the conversion limit")
	}
	return buf.String(), nil
}

func checkDocument(v any, remaining *int, depth int) error {
	*remaining--
	if *remaining < 0 || depth > conversionDepth {
		return errors.New("document exceeds the node or nesting limit")
	}
	switch v := v.(type) {
	case map[string]any:
		for _, item := range v {
			if err := checkDocument(item, remaining, depth+1); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range v {
			if err := checkDocument(item, remaining, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

type xmlElement struct {
	Name       string       `json:"name"`
	Namespace  string       `json:"namespace,omitempty"`
	Attributes []xml.Attr   `json:"attributes,omitempty"`
	Content    []xmlContent `json:"content,omitempty"`
}

type xmlContent struct {
	Text    *string     `json:"text,omitempty"`
	Element *xmlElement `json:"element,omitempty"`
}

func decodeXML(data []byte) (any, error) {
	d := xml.NewDecoder(bytes.NewReader(data))
	var root *xmlElement
	var stack []*xmlElement
	var text strings.Builder
	flushText := func() {
		if text.Len() != 0 {
			value := text.String()
			parent := stack[len(stack)-1]
			parent.Content = append(parent.Content, xmlContent{Text: &value})
			text.Reset()
		}
	}
	for tokens := 0; tokens < conversionNodes; tokens++ {
		token, err := d.Token()
		if err == io.EOF && root != nil && len(stack) == 0 {
			raw, err := json.Marshal(root)
			if err != nil {
				return nil, err
			}
			return DecodeFormat("json", raw)
		}
		if err != nil {
			return nil, errors.New("invalid XML document")
		}
		switch token := token.(type) {
		case xml.Directive:
			return nil, errors.New("XML directives and entities are forbidden")
		case xml.ProcInst:
			if token.Target != "xml" || root != nil || tokens != 0 {
				return nil, errors.New("XML processing instructions are forbidden")
			}
		case xml.StartElement:
			if len(stack) >= conversionDepth {
				return nil, errors.New("XML exceeds the nesting limit")
			}
			flushText()
			element := &xmlElement{Name: token.Name.Local, Namespace: token.Name.Space}
			declarations := 0
			for _, a := range token.Attr {
				if a.Name.Space == "xmlns" || (a.Name.Space == "" && a.Name.Local == "xmlns") {
					declarations++
					if declarations > xmlNamespaceDeclarationsPerElement {
						return nil, errors.New("XML exceeds the namespace declaration limit")
					}
					continue
				}
				if len(element.Attributes) >= xmlAttributesPerElement {
					return nil, errors.New("XML exceeds the attribute limit")
				}
				element.Attributes = append(element.Attributes, a)
			}
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.Content = append(parent.Content, xmlContent{Element: element})
			} else if root == nil {
				root = element
			} else {
				return nil, errors.New("XML requires one root element")
			}
			stack = append(stack, element)
		case xml.EndElement:
			flushText()
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) > 0 {
				text.Write(token)
			} else if strings.TrimSpace(string(token)) != "" {
				return nil, errors.New("unexpected text outside the XML element")
			}
		}
	}
	return nil, errors.New("XML exceeds the token limit")
}

func encodeXML(e *xml.Encoder, node xmlElement, parentNamespace string, depth int) error {
	name := xml.Name{Local: node.Name, Space: node.Namespace}
	if depth > conversionDepth || !xmlName(node.Name) || len(node.Attributes) > xmlAttributesPerElement {
		return errors.New("invalid or oversized XML element")
	}
	for _, attr := range node.Attributes {
		if !xmlName(attr.Name.Local) || attr.Name.Space == "xmlns" || attr.Name.Local == "xmlns" {
			return errors.New("invalid XML attribute name")
		}
	}
	attrs := node.Attributes
	if node.Namespace == "" && parentNamespace != "" {
		// The encoder declares nonempty default namespaces but does not clear them.
		attrs = append([]xml.Attr{{Name: xml.Name{Local: "xmlns"}}}, attrs...)
	}
	if err := e.EncodeToken(xml.StartElement{Name: name, Attr: attrs}); err != nil {
		return fmt.Errorf("XML start element: %w", err)
	}
	for _, child := range node.Content {
		switch {
		case child.Element != nil && child.Text == nil:
			if err := encodeXML(e, *child.Element, node.Namespace, depth+1); err != nil {
				return err
			}
		case child.Text != nil && child.Element == nil:
			if err := e.EncodeToken(xml.CharData(*child.Text)); err != nil {
				return err
			}
		default:
			return errors.New("XML content must contain one text or element value")
		}
	}
	return e.EncodeToken(xml.EndElement{Name: name})
}

func xmlName(name string) bool {
	if len(name) == 0 || len(name) > 256 {
		return false
	}
	for i, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' ||
			i > 0 && (c >= '0' && c <= '9' || c == '-' || c == '.')) {
			return false
		}
	}
	return true
}
