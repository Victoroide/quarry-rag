// Package wordprocessingml defines the schema identifiers used by Word packages.
package wordprocessingml

import "net/url"

const (
	openXMLHost   = "schemas.openxmlformats.org"
	strictHost    = "purl.oclc.org"
	microsoftHost = "schemas.microsoft.com"
	xmlHost       = "www.w3.org"
)

// Namespaces identify supported package and document vocabularies.
var (
	Word       = schemaURI(openXMLHost, "/wordprocessingml/2006/main")
	StrictWord = schemaURI(strictHost, "/ooxml/wordprocessingml/main")

	OfficeRelationships       = schemaURI(openXMLHost, "/officeDocument/2006/relationships")
	StrictOfficeRelationships = schemaURI(strictHost, "/ooxml/officeDocument/relationships")
	PackageRelationships      = schemaURI(openXMLHost, "/package/2006/relationships")
	PackageContentTypes       = schemaURI(openXMLHost, "/package/2006/content-types")

	Math       = schemaURI(openXMLHost, "/officeDocument/2006/math")
	StrictMath = schemaURI(strictHost, "/ooxml/officeDocument/math")

	Compatibility = schemaURI(openXMLHost, "/markup-compatibility/2006")
	WordShape     = schemaURI(microsoftHost, "/office/word/2010/wordprocessingShape")

	Presentation       = schemaURI(openXMLHost, "/presentationml/2006/main")
	StrictPresentation = schemaURI(strictHost, "/ooxml/presentationml/main")
	Spreadsheet        = schemaURI(openXMLHost, "/spreadsheetml/2006/main")
	StrictSpreadsheet  = schemaURI(strictHost, "/ooxml/spreadsheetml/main")
	Drawing            = schemaURI(openXMLHost, "/drawingml/2006/main")
	StrictDrawing      = schemaURI(strictHost, "/ooxml/drawingml/main")
	Diagram            = schemaURI(openXMLHost, "/drawingml/2006/diagram")
	StrictDiagram      = schemaURI(strictHost, "/ooxml/drawingml/diagram")
	Chart              = schemaURI(openXMLHost, "/drawingml/2006/chart")
	StrictChart        = schemaURI(strictHost, "/ooxml/drawingml/chart")
	Drawing2010        = schemaURI(microsoftHost, "/office/drawing/2010/main")

	XML   = schemaURI(xmlHost, "/XML/1998/namespace")
	XMLNS = schemaURI(xmlHost, "/2000/xmlns/")
)

func schemaURI(host, path string) string {
	uri := url.URL{Scheme: "http", Host: host, Path: path}
	return uri.String()
}
