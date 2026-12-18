A new subscription has been created.

Subscription: {{.SubscriptionID}}
{{if .PlanName}}Plan: {{.PlanName}}{{else}}Plan ID: {{.PlanID}}{{end}}
Gateway: {{.Gateway}}
{{if .UserEmail}}User: {{.UserEmail}}{{else}}User ID: {{.UserID}}{{end}}
Time: {{.Timestamp}}