A payment has been completed.

Amount: {{.Amount}}
Gateway: {{.Gateway}}
{{if .UserEmail}}User: {{.UserEmail}}{{else}}User ID: {{.UserID}}{{end}}
Invoice: {{.InvoiceID}}
Payment: {{.ExternalID}}
Paid at: {{.PaidAt}}