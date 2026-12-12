package api

const docsHTML = `<!DOCTYPE html>
<html>
<head>
<meta charset="utf-8">
<title>DAIV Sandbox - Swagger UI</title>
<link rel="stylesheet" href="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui.css">
</head>
<body>
<div id="swagger-ui"></div>
<script src="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
<script>
window.ui = SwaggerUIBundle({url: "openapi.json", dom_id: "#swagger-ui", presets: [SwaggerUIBundle.presets.apis]});
</script>
</body>
</html>
`

const redocHTML = `<!DOCTYPE html>
<html>
<head>
<meta charset="utf-8">
<title>DAIV Sandbox - ReDoc</title>
</head>
<body>
<redoc spec-url="openapi.json"></redoc>
<script src="https://cdn.jsdelivr.net/npm/redoc@2/bundles/redoc.standalone.js"></script>
</body>
</html>
`
