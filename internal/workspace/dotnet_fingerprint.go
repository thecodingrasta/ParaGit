package workspace

import (
	"bytes"
	"encoding/xml"
	"io"
	"strings"

	"paragit/internal/model"
)

const msbuildNamespace = "http://schemas.microsoft.com/developer/msbuild/2003"

// legacyProjectFingerprint projects out only literal, unconditional source
// registrations in known legacy C# projects. Custom evaluation makes static
// interpretation incomplete, so those projects keep a whole-file digest.
func legacyProjectFingerprint(body []byte) (string, bool) {
	decoder := xml.NewDecoder(bytes.NewReader(body))
	var result bytes.Buffer
	encoder := xml.NewEncoder(&result)
	for {
		token, err := decoder.Token()
		if err != nil {
			return "", false
		}
		switch value := token.(type) {
		case xml.StartElement:
			if value.Name.Local != "Project" || value.Name.Space != msbuildNamespace {
				return "", false
			}
			for _, attribute := range value.Attr {
				if attribute.Name.Local == "Sdk" || indirection(attribute.Value) {
					return "", false
				}
			}
			if encoder.EncodeToken(value) != nil || !projectChildren(decoder, encoder, value, true, 0) || encoder.Flush() != nil {
				return "", false
			}
			for {
				token, err = decoder.Token()
				if err == io.EOF {
					return "msbuild-source-v1:" + model.Hash(result.Bytes()), true
				}
				if err != nil || !xmlTrivia(token) {
					return "", false
				}
			}
		case xml.ProcInst:
			if value.Target != "xml" {
				return "", false
			}
		default:
			if !xmlTrivia(token) {
				return "", false
			}
		}
	}
}

// Decode XML first. Numeric character references can encode MSBuild's item
// and property-function syntax. Such expressions may depend on Compile.
func indirection(value string) bool {
	value = strings.Map(func(char rune) rune {
		switch char {
		case ' ', '\t', '\r', '\n':
			return -1
		default:
			return char
		}
	}, value)
	return strings.Contains(value, "@(") || strings.Contains(value, "$([") || strings.Contains(value, "%(")
}

func literalAttributes(element xml.StartElement) bool {
	for _, attribute := range element.Attr {
		if indirection(attribute.Value) {
			return false
		}
	}
	return true
}

func xmlTrivia(token xml.Token) bool {
	switch value := token.(type) {
	case xml.Comment:
		return true
	case xml.CharData:
		return len(bytes.TrimSpace(value)) == 0
	default:
		return false
	}
}

func standardMSBuildImport(element xml.StartElement) bool {
	for _, attribute := range element.Attr {
		if attribute.Name.Local == "Project" {
			switch attribute.Value {
			case `$(MSBuildToolsPath)\Microsoft.CSharp.targets`,
				`$(MSBuildBinPath)\Microsoft.CSharp.targets`,
				`$(MSBuildExtensionsPath)\$(MSBuildToolsVersion)\Microsoft.Common.props`:
				return true
			}
		}
	}
	return false
}

func literalCompile(element xml.StartElement) bool {
	if element.Name.Local != "Compile" || len(element.Attr) != 1 {
		return false
	}
	attribute := element.Attr[0]
	return attribute.Name == (xml.Name{Local: "Include"}) &&
		strings.HasSuffix(strings.ToLower(attribute.Value), ".cs") &&
		!strings.ContainsAny(attribute.Value, "$@%*?;")
}

func projectChildren(decoder *xml.Decoder, encoder *xml.Encoder, parent xml.StartElement, root bool, depth int) bool {
	if depth > 128 {
		return false
	}
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		switch child := token.(type) {
		case xml.EndElement:
			return encoder.EncodeToken(child) == nil
		case xml.StartElement:
			if child.Name.Space != msbuildNamespace || !literalAttributes(child) {
				return false
			}
			switch child.Name.Local {
			case "Target", "UsingTask", "ImportGroup":
				return false
			case "Import":
				if !root || !standardMSBuildImport(child) {
					return false
				}
			}
			if root && child.Name.Local == "ItemGroup" && len(child.Attr) == 0 {
				if !projectItems(decoder, encoder, child, depth+1) {
					return false
				}
				continue
			}
			if encoder.EncodeToken(child) != nil || !projectChildren(decoder, encoder, child, false, depth+1) {
				return false
			}
		case xml.CharData:
			if indirection(string(child)) {
				return false
			}
			// Property and item metadata text can be meaningful, including
			// surrounding spaces. Only discard whitespace in structural groups.
			structural := root || parent.Name.Local == "ItemGroup" || parent.Name.Local == "PropertyGroup"
			if (!structural || !xmlTrivia(child)) && encoder.EncodeToken(child) != nil {
				return false
			}
		case xml.Comment:
		default:
			return false
		}
	}
}

func projectItems(decoder *xml.Decoder, encoder *xml.Encoder, group xml.StartElement, depth int) bool {
	started := false
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		switch item := token.(type) {
		case xml.EndElement:
			return !started || encoder.EncodeToken(item) == nil
		case xml.StartElement:
			if item.Name.Space != msbuildNamespace || !literalAttributes(item) {
				return false
			}
			switch item.Name.Local {
			case "Import", "ImportGroup", "Target", "UsingTask":
				return false
			}
			if literalCompile(item) {
				var extra []xml.Token
				bare := true
				for {
					token, err = decoder.Token()
					if err != nil {
						return false
					}
					if _, end := token.(xml.EndElement); end {
						break
					}
					if xmlTrivia(token) {
						extra = append(extra, xml.CopyToken(token))
						continue
					}
					extra = append(extra, xml.CopyToken(token))
					bare = false
					break
				}
				if bare {
					continue
				}
				if !started && encoder.EncodeToken(group) != nil {
					return false
				}
				started = true
				if encoder.EncodeToken(item) != nil {
					return false
				}
				for _, buffered := range extra {
					switch child := buffered.(type) {
					case xml.StartElement:
						if child.Name.Space != msbuildNamespace || !literalAttributes(child) {
							return false
						}
						switch child.Name.Local {
						case "Import", "ImportGroup", "Target", "UsingTask":
							return false
						}
						if encoder.EncodeToken(child) != nil || !projectChildren(decoder, encoder, child, false, depth+1) {
							return false
						}
					case xml.CharData:
						if indirection(string(child)) || encoder.EncodeToken(child) != nil {
							return false
						}
					}
				}
				if !projectChildren(decoder, encoder, item, false, depth+1) {
					return false
				}
				continue
			}
			if !started && encoder.EncodeToken(group) != nil {
				return false
			}
			started = true
			if encoder.EncodeToken(item) != nil || !projectChildren(decoder, encoder, item, false, depth+1) {
				return false
			}
		default:
			if !xmlTrivia(token) {
				return false
			}
		}
	}
}
