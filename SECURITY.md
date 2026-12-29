# Política de seguridad

## Versiones con soporte

Solo la última versión publicada recibe correcciones de seguridad.

## Reportar una vulnerabilidad

No abras un issue público. Usá **Security → Report a vulnerability** en este
repositorio, que abre un reporte privado.

Incluí la versión, cómo reproducirlo y el impacto. **No adjuntes certificados,
claves privadas, tokens de WSAA ni CUITs reales**: alcanza con datos ficticios.

## Qué hace la librería con las credenciales

- No guarda ni registra credenciales. El certificado, la clave y el
  `TokenStore` los provee cada aplicación.
- `wsaa.TokenAcceso` y `wsfev1.Auth` ocultan token y sign al imprimirlos con
  `fmt` o `slog`, y los errores de `soap` los quitan de la respuesta que citan.
  `json.Marshal` de `TokenAcceso` **sí** los incluye, porque los `TokenStore` lo
  necesitan: no lo uses para registrar.
- Token y sign son credenciales al portador válidas hasta 12 horas. Guardalos
  cifrados (por ejemplo con `cert.KeyVault` y la clave del store como AAD).
- El cliente HTTP no sigue redirecciones, para no reenviar credenciales a otro
  host.
