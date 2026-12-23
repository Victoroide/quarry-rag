-- The number of the rules that produced a document's text, and the number that
-- holds for its text and chunks together, which completion writes. Existing rows
-- keep none. The columns are nullable without a default, so no row is rewritten.
ALTER TABLE documents
    ADD COLUMN text_extraction_version INTEGER,
    ADD COLUMN extraction_version INTEGER;

-- The number of the rules that read the embedded text in manifest. Text detection
-- joins that text with its own result later, perhaps in another release.
ALTER TABLE document_pdf_extractions
    ADD COLUMN manifest_extraction_version INTEGER;

-- A writer that predates the columns can still replace the text of a document.
-- The number of the earlier text does not describe the new one.
CREATE FUNCTION clear_replaced_document_extraction_version() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
    NEW.text_extraction_version := NULL;
    NEW.extraction_version := NULL;
    RETURN NEW;
END
$$;

CREATE TRIGGER documents_clear_replaced_extraction_version
BEFORE UPDATE OF content ON documents
FOR EACH ROW WHEN (
    OLD.text_extraction_version IS NOT NULL
    AND (OLD.content COLLATE "C") IS DISTINCT FROM (NEW.content COLLATE "C")
    AND OLD.text_extraction_version IS NOT DISTINCT FROM NEW.text_extraction_version
)
EXECUTE FUNCTION clear_replaced_document_extraction_version();
