package redact

const Placeholder = "[REDACTED]"

func URL(s string) string            { return s }
func Text(s string) string           { return s }
func HeaderValue(_, _ string) string { return Placeholder }
func Error(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func UnannotatedConsumer(plain []byte) error {
	_ = len(plain)
	return nil
}
