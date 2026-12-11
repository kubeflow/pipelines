# Read operations from the current Swagger, skipping path metadata.
def swagger_routes:
  .paths
  | if type != "object" then error("Swagger is missing a paths object") else to_entries[] end
  | .key as $path
  | .value | keys_unsorted[]
  | select(. != "parameters" and (startswith("x-") | not))
  | {method: ascii_upcase, path: $path};

# Read the plain-text entries for retired and HTTP-only routes outside Swagger.
def supplemental_routes:
  $supplemental | split("\n")[]
  | gsub("^[[:space:]]+|[[:space:]]+$"; "")
  | select(length > 0 and (startswith("#") | not))
  | . as $line
  | capture("^(?<method>[A-Z]+)[[:blank:]]+(?<path>[^[:space:]]+)$")
    // error("Invalid supplemental route: \($line)");

# Fill path parameters with a dummy ID and check that the probe can use the route.
def normalize_route:
  .path |= gsub("\\{[A-Za-z_][A-Za-z0-9_.]*\\}"; "00000000-0000-0000-0000-000000000000")
  | if (.method | IN("DELETE", "GET", "PATCH", "POST", "PUT") | not) then
      error("Unsupported maintenance probe method: \(.method) \(.path)")
    elif (.path | test("^/apis/(v1alpha1|v1beta1|v2|v2beta1)/[^[:space:][:cntrl:]?#{}\\\\]+$") | not) then
      error("Invalid maintenance probe path: \(.path)")
    else . end;

# The same v2 handlers also serve the v2beta1 compatibility paths.
def with_legacy_alias:
  .,
  (select(.path | startswith("/apis/v2/"))
   | .path |= ("/apis/v2beta1/" + ltrimstr("/apis/v2/")));

# Validate both inventories before emitting tab-separated method/path pairs.
[swagger_routes] as $documented
| [supplemental_routes] as $additional
| if ($documented | length) == 0 then error("Swagger contains no HTTP operations")
  elif ($additional | length) == 0 then error("Supplemental inventory contains no HTTP operations")
  else $documented + $additional end
| map(normalize_route | with_legacy_alias)
| unique_by([.method, .path])[]
| [.method, .path] | @tsv
