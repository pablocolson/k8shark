package hub

import (
	"context"
	"fmt"
	"go/ast"
	goparser "go/parser"
	gotoken "go/token"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const ingressInventoryTTL = 30 * time.Second

type ingressBackend struct{ namespace, service string }

type ingressInventory struct {
	hosts       map[string]map[ingressBackend]struct{}
	namespaces  namespaceTarget
	controller  map[netip.Addr]struct{}
	publicIPs   map[netip.Addr]struct{}
	errors      []string
	ready       bool
	ipTargetsOK bool
}

func newIngressInventory() *ingressInventory {
	return &ingressInventory{
		hosts: map[string]map[ingressBackend]struct{}{}, controller: map[netip.Addr]struct{}{},
		publicIPs: map[netip.Addr]struct{}{}, errors: []string{},
	}
}

func (i *ingressInventory) add(host, ns, service string) {
	if !validNamespace(ns) || service == "" {
		return
	}
	i.namespaces.add(ns)
	if host = ingressHost(host); host == "" {
		return
	}
	if i.hosts[host] == nil {
		i.hosts[host] = map[ingressBackend]struct{}{}
	}
	i.hosts[host][ingressBackend{ns, service}] = struct{}{}
}

func ingressHost(host string) string {
	host = strings.TrimSpace(host)
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

func (i *ingressInventory) match(host string) namespaceTarget {
	host = ingressHost(host)
	var out namespaceTarget
	for b := range i.hosts[host] {
		out.add(b.namespace)
	}
	if _, suffix, ok := strings.Cut(host, "."); ok {
		for b := range i.hosts["*."+suffix] {
			out.add(b.namespace)
		}
	}
	return out
}

func parsedIP(raw string) netip.Addr {
	ip, _ := netip.ParseAddr(raw)
	if ip.Zone() != "" {
		return netip.Addr{}
	}
	return ip.Unmap()
}

type kubeIngress struct {
	Metadata objMeta `json:"metadata"`
	Spec     struct {
		DefaultBackend *kubeIngressBackend `json:"defaultBackend"`
		Rules          []struct {
			Host string `json:"host"`
			HTTP struct {
				Paths []struct {
					Backend kubeIngressBackend `json:"backend"`
				} `json:"paths"`
			} `json:"http"`
		} `json:"rules"`
	} `json:"spec"`
}

type kubeIngressBackend struct {
	Service struct{ Name string } `json:"service"`
}

type traefikRoute struct {
	Metadata objMeta `json:"metadata"`
	Spec     struct {
		Routes []struct {
			Match    string `json:"match"`
			Services []struct {
				Name, Namespace, Kind string
			} `json:"services"`
		} `json:"routes"`
	} `json:"spec"`
}

// Traefik's literal host matchers and boolean operators are also Go
// expressions. Inspect the syntax tree; do not treat strings in other
// matchers or negated hosts as routing targets.
func traefikHosts(rule string) []string {
	if len(rule) > 16<<10 {
		return nil
	}
	expr, err := goparser.ParseExpr(rule)
	if err != nil {
		return nil
	}
	var hosts []string
	var visit func(ast.Expr)
	visit = func(expr ast.Expr) {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			visit(e.X)
		case *ast.BinaryExpr:
			if e.Op == gotoken.LAND || e.Op == gotoken.LOR {
				visit(e.X)
				visit(e.Y)
			}
		case *ast.CallExpr:
			f, ok := e.Fun.(*ast.Ident)
			if !ok || (f.Name != "Host" && f.Name != "HostSNI") {
				return
			}
			for _, arg := range e.Args {
				if literal, ok := arg.(*ast.BasicLit); ok && literal.Kind == gotoken.STRING {
					if host, err := strconv.Unquote(literal.Value); err == nil && host != "" && !strings.Contains(host, "*") {
						hosts = append(hosts, host)
					}
				}
			}
		}
	}
	visit(expr)
	return hosts
}

type controllerService struct {
	Spec struct {
		ExternalIPs    []string `json:"externalIPs"`
		LoadBalancerIP string   `json:"loadBalancerIP"`
	} `json:"spec"`
	Status struct {
		LoadBalancer struct {
			Ingress []struct{ IP string } `json:"ingress"`
		} `json:"loadBalancer"`
	} `json:"status"`
}

type controllerPod struct {
	Spec struct {
		HostNetwork bool `json:"hostNetwork"`
	} `json:"spec"`
	Status struct {
		PodIP  string                `json:"podIP"`
		PodIPs []struct{ IP string } `json:"podIPs"`
	} `json:"status"`
}

func inventoryList[T any](ctx context.Context, r *resolver, i *ingressInventory, path, selector string, optional bool) ([]T, bool) {
	items, status, err := listSelected[T](ctx, r, path, "", selector)
	if err == nil {
		return items, true
	}
	switch {
	case optional && status == http.StatusNotFound:
		i.errors = append(i.errors, path+" is not installed (CRD absent)")
		return nil, true
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		i.errors = append(i.errors, fmt.Sprintf("cannot list %s: %v (check hub RBAC)", path, err))
	default:
		i.errors = append(i.errors, fmt.Sprintf("cannot list %s: %v", path, err))
	}
	return nil, false
}

func loadIngressInventory(ctx context.Context, r *resolver, cfg IsolationOptions) *ingressInventory {
	i := newIngressInventory()
	if !r.enabled() {
		i.errors = append(i.errors, "Kubernetes access unavailable; ingress inventory disabled")
		return i
	}
	i.ready, i.ipTargetsOK = true, true
	if cfg.HostsFromIngress {
		items, ok := inventoryList[kubeIngress](ctx, r, i, "/apis/networking.k8s.io/v1/ingresses", "", false)
		i.ipTargetsOK = ok
		for _, it := range items {
			if b := it.Spec.DefaultBackend; b != nil {
				i.add("", it.Metadata.Namespace, b.Service.Name)
			}
			for _, rule := range it.Spec.Rules {
				for _, path := range rule.HTTP.Paths {
					i.add(rule.Host, it.Metadata.Namespace, path.Backend.Service.Name)
				}
			}
		}
	}
	if cfg.HostsFromIngressRoute {
		for _, group := range []string{"traefik.io", "traefik.containo.us"} {
			for _, resource := range []string{"ingressroutes", "ingressroutetcps"} {
				path := "/apis/" + group + "/v1alpha1/" + resource
				items, ok := inventoryList[traefikRoute](ctx, r, i, path, "", true)
				i.ipTargetsOK = i.ipTargetsOK && ok
				for _, it := range items {
					for _, rule := range it.Spec.Routes {
						hosts := traefikHosts(rule.Match)
						for _, svc := range rule.Services {
							if svc.Kind != "" && svc.Kind != "Service" {
								i.ipTargetsOK = false // cannot enumerate this backend
								continue
							}
							ns := svc.Namespace
							if ns == "" {
								ns = it.Metadata.Namespace
							}
							i.add("", ns, svc.Name)
							for _, host := range hosts {
								i.add(host, ns, svc.Name)
							}
						}
					}
				}
			}
		}
	}

	base := "/api/v1"
	if cfg.IngressNamespace != "" {
		base += "/namespaces/" + url.PathEscape(cfg.IngressNamespace)
	}
	services, _ := inventoryList[controllerService](ctx, r, i, base+"/services", cfg.IngressSelector, false)
	for _, s := range services {
		addIP(i.publicIPs, s.Spec.LoadBalancerIP)
		for _, ip := range s.Spec.ExternalIPs {
			addIP(i.publicIPs, ip)
		}
		for _, a := range s.Status.LoadBalancer.Ingress {
			addIP(i.publicIPs, a.IP)
		}
	}
	pods, _ := inventoryList[controllerPod](ctx, r, i, base+"/pods", cfg.IngressSelector, false)
	for _, p := range pods {
		if !p.Spec.HostNetwork {
			addIP(i.controller, p.Status.PodIP)
			for _, ip := range p.Status.PodIPs {
				addIP(i.controller, ip.IP)
			}
		}
	}
	return i
}

func addIP(m map[netip.Addr]struct{}, raw string) {
	if ip := parsedIP(raw); ip.IsValid() {
		m[ip] = struct{}{}
	}
}
