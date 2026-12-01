package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func integer(k string, d, min, max int) int {
	v, e := strconv.Atoi(env(k, strconv.Itoa(d)))
	if e != nil || v < min || v > max {
		log.Fatalf("invalid %s", k)
	}
	return v
}

type Kube struct {
	cfg                           *rest.Config
	core                          *coreclient.CoreV1Client
	ns, container, selector, node string
}

func newKube() (*Kube, error) {
	var c *rest.Config
	var e error
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
		c, e = rest.InClusterConfig()
	} else {
		c, e = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{}).ClientConfig()
	}
	if e != nil {
		return nil, e
	}
	c.UserAgent = "harvester-gpu-exporter/v0.3.0"
	client, e := coreclient.NewForConfig(c)
	if e != nil {
		return nil, e
	}
	return &Kube{c, client, env("DRIVER_NAMESPACE", "harvester-system"), env("DRIVER_CONTAINER", "nvidia-driver-ctr"), env("DRIVER_SELECTOR", "app.kubernetes.io/name=nvidia-driver-runtime"), os.Getenv("GPU_NODE")}, nil
}
func (k *Kube) discover(ctx context.Context) (map[string]string, []string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	list, e := k.core.Pods(k.ns).List(ctx, metav1.ListOptions{LabelSelector: k.selector})
	if e != nil {
		return nil, nil, e
	}
	ready := map[string]string{}
	seen := map[string]bool{}
	ambiguous := map[string]bool{}
	for _, p := range list.Items {
		n := p.Spec.NodeName
		if n == "" || (k.node != "" && n != k.node) || p.DeletionTimestamp != nil {
			continue
		}
		seen[n] = true
		if p.Status.Phase != corev1.PodRunning {
			continue
		}
		for _, c := range p.Status.ContainerStatuses {
			if c.Name == k.container && c.Ready {
				if _, exists := ready[n]; exists {
					ambiguous[n] = true
				}
				ready[n] = p.Name
				break
			}
		}
	}
	bad := []string{}
	for n := range seen {
		if _, ok := ready[n]; !ok || ambiguous[n] {
			delete(ready, n)
			bad = append(bad, n)
		}
	}
	if k.node != "" && !seen[k.node] {
		bad = append(bad, k.node)
	}
	return ready, bad, nil
}
func (k *Kube) run(pod string) Remote {
	return func(parent context.Context, args []string, allowed ...int) (string, error) {
		ctx, cancel := context.WithTimeout(parent, 25*time.Second)
		defer cancel()
		u := k.core.RESTClient().Post().Namespace(k.ns).Resource("pods").Name(pod).SubResource("exec").URL()
		q := u.Query()
		q.Set("container", k.container)
		q.Set("stdout", "true")
		q.Set("stderr", "true")
		q.Set("stdin", "false")
		q.Set("tty", "false")
		q["command"] = args
		u.RawQuery = q.Encode()
		ws, e := remotecommand.NewWebSocketExecutor(k.cfg, "GET", u.String())
		if e != nil {
			return "", e
		}
		spdy, e := remotecommand.NewSPDYExecutor(k.cfg, "POST", u)
		if e != nil {
			return "", e
		}
		ex, e := remotecommand.NewFallbackExecutor(ws, spdy, func(err error) bool { return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err) })
		if e != nil {
			return "", e
		}
		var out, stderr bytes.Buffer
		e = ex.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &out, Stderr: &stderr})
		if e != nil {
			var status interface{ ExitStatus() int }
			if errors.As(e, &status) {
				for _, a := range allowed {
					if status.ExitStatus() == a {
						return out.String(), nil
					}
				}
			}
			return "", fmt.Errorf("exec %s: %w; stderr: %.500s", args[0], e, stderr.String())
		}
		return out.String(), nil
	}
}
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	k, e := newKube()
	if e != nil {
		log.Fatal(e)
	}
	workers := integer("COLLECTION_WORKERS", 4, 1, 32)
	interval := time.Duration(integer("COLLECTION_INTERVAL_SECONDS", 2, 1, 600)) * time.Second
	deadline := time.Duration(integer("NODE_TIMEOUT_SECONDS", 120, 30, 900)) * time.Second
	port := integer("PORT", 9835, 1, 65535)
	var cache atomic.Value
	cache.Store("# TYPE harvester_gpm_collection_up gauge\nharvester_gpm_collection_up 0\n# TYPE harvester_gpu_discovery_up gauge\nharvester_gpu_discovery_up 0\n")
	var ready atomic.Bool
	go func() {
		for ctx.Err() == nil {
			m := newMetrics()
			pods, bad, e := k.discover(ctx)
			m.add("harvester_gpu_discovery_up", nil, flag(e == nil && len(pods) > 0 && len(bad) == 0))
			all := e == nil && len(pods) > 0 && len(bad) == 0
			if e != nil {
				log.Printf("discovery failed: %v", e)
			}
			for _, n := range bad {
				m.add("harvester_gpm_node_collection_up", map[string]string{"node": n}, 0)
				m.add("harvester_gpu_physical_inventory_up", map[string]string{"node": n}, 0)
				m.add("harvester_gpu_vgpu_inventory_up", map[string]string{"node": n}, 0)
			}
			type result struct {
				m  *Metrics
				ok bool
			}
			results := make(chan result, len(pods))
			sem := make(chan struct{}, workers)
			var wg sync.WaitGroup
			for n, p := range pods {
				wg.Add(1)
				go func(node, pod string) {
					defer wg.Done()
					select {
					case sem <- struct{}{}:
					case <-ctx.Done():
						return
					}
					defer func() { <-sem }()
					c, cancel := context.WithTimeout(ctx, deadline)
					defer cancel()
					nm, ok := collectNode(c, node, k.run(pod))
					results <- result{nm, ok}
				}(n, p)
			}
			wg.Wait()
			close(results)
			for r := range results {
				m.merge(r.m)
				all = all && r.ok
			}
			m.add("harvester_gpm_collection_up", nil, flag(all))
			cache.Store(m.text())
			ready.Store(true)
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
		}
	}()
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "OK") })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if !ready.Load() {
			http.Error(w, "initial collection pending", 503)
			return
		}
		fmt.Fprintln(w, "OK")
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		fmt.Fprint(w, cache.Load().(string))
	})
	server := &http.Server{Addr: fmt.Sprintf("%s:%d", env("BIND_ADDRESS", "127.0.0.1"), port), Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		server.Shutdown(c)
	}()
	log.Printf("Exporter listening on %s", server.Addr)
	if e := server.ListenAndServe(); e != nil && !errors.Is(e, http.ErrServerClosed) {
		log.Fatal(e)
	}
}
